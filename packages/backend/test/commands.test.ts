import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '../convex/_generated/api'
import { RELAY_MAX_MS } from '../convex/commands'
import { GATEWAY_SECRET, heartbeat, installNetworks, sealed, setup, type T } from './setup'
import { coreMode, type Keys, localMode, makeKeys, signInCore } from './coreTokens'

// Core mode's commands (ADR 0016 of the v2 repository, phase 3 slice 3b): the backend relays a
// device's signed command and grant as one opaque payload and builds none of its own; a row ends
// at its grant's deadline; and no command the server would make on its own is queued.

let keys: Keys
beforeAll(async () => {
  keys = await makeKeys()
})
beforeEach(() => coreMode(keys))
afterEach(() => {
  localMode()
  vi.useRealTimers()
})

const code = async (call: Promise<unknown>) => {
  try {
    await call
  } catch (error) {
    const data = (error as { data?: unknown }).data
    if (data && typeof data === 'object' && 'code' in data) return (data as { code: string }).code
    return typeof data === 'string' ? data : String(error)
  }
  return 'accepted'
}

const SIGNED = JSON.stringify({ v: 1, command: 'AAAA', sig: 'sig', grant: 'a.b.c' })

async function chatOf(t: T, userId: string, portalId = 'portal_1') {
  return await t.run(async (ctx) => {
    await ctx.db.insert('networkAccounts', {
      userId,
      network: 'whatsapp',
      loginId: `login_${portalId}`,
      state: 'CONNECTED',
      updatedAt: Date.now(),
      hostId: 'whatsapp-1',
    })
    return await ctx.db.insert('chats', {
      userId,
      network: 'whatsapp',
      loginId: `login_${portalId}`,
      portalId,
      kind: 'dm',
      lastMessageAt: 0,
      unreadCount: 0,
      pinned: false,
      archived: false,
      view: 'inbox',
    })
  })
}

const outbox = (t: T) => t.run(async (ctx) => await ctx.db.query('outbox').collect())
const payloads = (t: T) => t.run(async (ctx) => await ctx.db.query('outboxPayloads').collect())

describe('relaying signed commands', () => {
  it('queues the payload as it is, for the chat’s host, ending at the grant’s deadline', async () => {
    const t = setup()
    await installNetworks(t)
    const alice = await signInCore(t, keys)
    const chatId = await chatOf(t, alice.userId)
    await heartbeat(t)
    const exp = Date.now() + 60_000
    const id = await alice.as.mutation(api.commands.relay, {
      signed: SIGNED,
      network: 'whatsapp',
      chatId,
      expiresAt: exp,
    })
    const rows = await outbox(t)
    expect(rows).toHaveLength(1)
    expect(rows[0]).toMatchObject({
      _id: id,
      payload: { type: 'signed' },
      chatId,
      loginId: 'login_portal_1',
      expiresAt: exp,
    })
    expect(rows[0]!.userId).toBe(alice.userId)
    const claimed = await t.mutation(api.gateway.claimCommands, {
      secret: GATEWAY_SECRET,
      limit: 10,
      hostIds: ['whatsapp-1'],
    })
    expect(claimed).toHaveLength(1)
    expect(claimed[0]).toMatchObject({ payload: { type: 'signed' }, signed: SIGNED, notAfter: exp })
    expect(claimed[0]!.sealed).toBeUndefined()
  })

  it('never keeps a row past the longest grant, and deletes its payload at the deadline', async () => {
    vi.useFakeTimers()
    const t = setup()
    await installNetworks(t)
    const alice = await signInCore(t, keys)
    const chatId = await chatOf(t, alice.userId)
    const before = Date.now()
    await alice.as.mutation(api.commands.relay, {
      signed: SIGNED,
      network: 'whatsapp',
      chatId,
      expiresAt: before + 24 * 3600_000,
    })
    const [row] = await outbox(t)
    expect(row!.expiresAt).toBe(row!.createdAt + RELAY_MAX_MS)
    expect(await payloads(t)).toHaveLength(1)
    vi.advanceTimersByTime(RELAY_MAX_MS + 1000)
    await t.finishInProgressScheduledFunctions()
    expect(await payloads(t)).toHaveLength(0)
    expect((await outbox(t))[0]!.state).toBe('expired')
  })

  it('refuses another person’s chat or account, an expired one, and one too long', async () => {
    const t = setup()
    await installNetworks(t)
    const alice = await signInCore(t, keys)
    const bob = await signInCore(t, keys)
    const bobsChat = await chatOf(t, bob.userId, 'portal_bob')
    const exp = Date.now() + 60_000
    expect(
      await code(
        alice.as.mutation(api.commands.relay, {
          signed: SIGNED,
          network: 'whatsapp',
          chatId: bobsChat,
          expiresAt: exp,
        }),
      ),
    ).toMatch(/doesn’t exist/)
    expect(
      await code(
        alice.as.mutation(api.commands.relay, {
          signed: SIGNED,
          network: 'whatsapp',
          loginId: 'login_portal_bob',
          expiresAt: exp,
        }),
      ),
    ).toMatch(/doesn’t exist/)
    expect(
      await code(
        alice.as.mutation(api.commands.relay, { signed: SIGNED, network: 'whatsapp', expiresAt: Date.now() - 1 }),
      ),
    ).toMatch(/expired/)
    expect(
      await code(
        alice.as.mutation(api.commands.relay, {
          signed: 'x'.repeat(128 * 1024 + 1),
          network: 'whatsapp',
          expiresAt: exp,
        }),
      ),
    ).toMatch(/too long/)
    expect(await outbox(t)).toHaveLength(0)
  })

  it('is core mode’s only: refused without Core identity', async () => {
    localMode()
    const t = setup()
    expect(
      await code(t.mutation(api.commands.relay, { signed: SIGNED, network: 'whatsapp', expiresAt: Date.now() + 1000 })),
    ).toBe('notAvailable')
  })
})

describe('core mode builds no command', () => {
  it('refuses a send, a read mark, a reaction, a login’s cancel and a disconnect', async () => {
    const t = setup()
    await installNetworks(t)
    const alice = await signInCore(t, keys)
    const chatId = await chatOf(t, alice.userId)
    const messageId = await t.run(async (ctx) => {
      return await ctx.db.insert('messages', {
        userId: alice.userId,
        chatId,
        network: 'whatsapp',
        eventId: 'evt_1',
        networkTs: 1,
        sortKey: '1',
        sender: { ghostId: 'g' },
        sealed: sealed('m'),
        sealedObjectId: 'evt_1',
        historical: false,
      })
    })
    // Thunks, each started only when awaited: a refusal started early would reject before
    // anything handles it.
    const refusals = [
      () =>
        alice.as.mutation(api.messages.send, {
          chatId,
          clientMessageId: 'client-message-0001',
          forBridge: sealed('b'),
          copy: sealed('c'),
        }),
      () => alice.as.mutation(api.chats.markRead, { chatId }),
      () => alice.as.mutation(api.messages.react, { chatId, messageId, key: '👍' }),
    ]
    for (const call of refusals) expect(await code(call())).toBe('notInCoreMode')
    const account = await t.run(async (ctx) => (await ctx.db.query('networkAccounts').first())!._id)
    expect(await code(alice.as.mutation(api.logins.logout, { networkAccountId: account }))).toBe('notInCoreMode')
    expect(await outbox(t)).toHaveLength(0)
  })

  it('queues no logout the server would make: an account of a network an admin removed reporting in', async () => {
    const t = setup()
    await installNetworks(t, ['whatsapp'])
    const alice = await signInCore(t, keys)
    await t.run(async (ctx) => {
      const row = await ctx.db.query('serverNetworks').first()
      await ctx.db.patch(row!._id, { installed: false })
    })
    await t.mutation(api.gateway.ingest, {
      secret: GATEWAY_SECRET,
      hostId: 'whatsapp-1',
      network: 'whatsapp',
      events: [
        { seq: 1, type: 'loginState', userId: alice.userId, loginId: 'login_x', at: Date.now(), state: 'CONNECTED' },
      ],
    })
    expect(await outbox(t)).toHaveLength(0)
  })
})

describe('chat incarnations', () => {
  it('keeps the newest incarnation a chat event names, never lowering it', async () => {
    const t = setup()
    await installNetworks(t)
    const alice = await signInCore(t, keys)
    let seq = 0
    const chat = (incarnation: number, deleted = false) =>
      t.mutation(api.gateway.ingest, {
        secret: GATEWAY_SECRET,
        hostId: 'whatsapp-1',
        network: 'whatsapp',
        events: [
          {
            seq: ++seq,
            type: 'chat',
            userId: alice.userId,
            loginId: 'login_a',
            at: Date.now(),
            portalId: 'portal_inc',
            kind: 'dm',
            sealed: sealed('chat'),
            incarnation,
            ...(deleted ? { deleted: true } : {}),
          },
        ],
      })
    const incarnation = () =>
      t.run(
        async (ctx) => (await ctx.db.query('chats').collect()).find((c) => c.portalId === 'portal_inc')?.incarnation,
      )
    await chat(1)
    expect(await incarnation()).toBe(1)
    await chat(2)
    expect(await incarnation()).toBe(2)
    await chat(1)
    expect(await incarnation()).toBe(2)
  })

  it('brings a deleted chat back when a newer incarnation arrives, and no late event of the old one hides it', async () => {
    const t = setup()
    await installNetworks(t)
    const alice = await signInCore(t, keys)
    let seq = 0
    const chat = (incarnation: number, deleted = false) =>
      t.mutation(api.gateway.ingest, {
        secret: GATEWAY_SECRET,
        hostId: 'whatsapp-1',
        network: 'whatsapp',
        events: [
          {
            seq: ++seq,
            type: 'chat',
            userId: alice.userId,
            loginId: 'login_a',
            at: Date.now(),
            portalId: 'portal_again',
            kind: 'dm',
            sealed: sealed('chat'),
            incarnation,
            ...(deleted ? { deleted: true } : {}),
          },
        ],
      })
    const row = () =>
      t.run(async (ctx) => (await ctx.db.query('chats').collect()).find((c) => c.portalId === 'portal_again')!)
    await chat(1)
    expect((await row()).view).toBe('inbox')
    await chat(1, true)
    expect(await row()).toMatchObject({ incarnation: 1, deleted: true, view: 'deleted' })
    // The same incarnation again doesn't undo its deletion.
    await chat(1)
    expect(await row()).toMatchObject({ incarnation: 1, deleted: true, view: 'deleted' })
    // Made again: incarnation 2, in the inbox.
    await chat(2)
    const again = await row()
    expect(again).toMatchObject({ incarnation: 2, view: 'inbox' })
    expect(again.deleted).toBeUndefined()
    // A late tombstone or update of incarnation 1 changes nothing.
    await chat(1, true)
    await chat(1)
    expect(await row()).toMatchObject({ incarnation: 2, view: 'inbox' })
    expect((await row()).deleted).toBeUndefined()
    // Incarnation 2's own deletion still counts.
    await chat(2, true)
    expect(await row()).toMatchObject({ incarnation: 2, deleted: true, view: 'deleted' })
  })
})
