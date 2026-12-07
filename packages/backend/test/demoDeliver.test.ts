import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { generateKeyPair, keyId, openJson, ready, toBase64Url, type KeyPair } from '@trioditis/crypto'
import { api } from '../convex/_generated/api'
import { coreMode, type Keys, localMode, makeKeys, signInCore, testProbes } from './coreTokens'
import { setup, type T } from './setup'

// Phase 2's live fixture (ADR 0016 of the v2 repository): `demo.deliver` hands the person's fixture
// chats what a bridge host would, sealed to their identity and applied by ingest, only on a check
// stack (core mode, the fixture probe, its marker and a loopback Core).

let keys: Keys
beforeAll(async () => {
  await ready()
  keys = await makeKeys()
})
beforeEach(() => coreMode(keys))
afterEach(() => localMode())

async function seeded(t: T, identity: KeyPair) {
  const signedIn = await signInCore(t, keys)
  const userId = signedIn.userId as string
  await t.run(async (ctx) => {
    const member = (await ctx.db
      .query('members')
      .withIndex('by_userId', (q) => q.eq('userId', userId))
      .unique())!
    await ctx.db.patch(member._id, {
      identityPublicKey: toBase64Url(identity.publicKey),
      identityKid: keyId(identity.publicKey),
    })
  })
  expect(await signedIn.as.action(api.demo.seedForMe, {})).toEqual({ seeded: true })
  return { as: signedIn.as, userId }
}

const chatOf = (t: T, portalId: string) =>
  t.run(async (ctx) => (await ctx.db.query('chats').collect()).find((c) => c.portalId === portalId)!)

describe('demo.deliver (the live fixture)', () => {
  it('is refused off a check stack, with the fixture probe off, and in local mode', async () => {
    const t = setup()
    testProbes('fixture')
    const identity = generateKeyPair()
    const { as } = await seeded(t, identity)
    const one = {
      type: 'message' as const,
      portalId: 'p_demo_bob',
      eventId: 'e_live_1',
      networkTs: Date.now(),
      from: 'g_demo_bob',
      plaintext: { type: 'text', body: 'hello' },
    }
    testProbes('step')
    await expect(as.action(api.demo.deliver, { events: [one] })).rejects.toThrow(/check stack/)
    testProbes('fixture')
    process.env.TRIODITIS_TEST_STACK = '0'
    await expect(as.action(api.demo.deliver, { events: [one] })).rejects.toThrow(/check stack/)
    testProbes('fixture')
    process.env.TRIODITIS_CORE_ISSUER = 'https://home.example.com'
    await expect(as.action(api.demo.deliver, { events: [one] })).rejects.toThrow(/check stack/)
    const messages = await t.run(async (ctx) => await ctx.db.query('messages').collect())
    expect(messages.some((m) => m.eventId === 'e_live_1')).toBe(false)
  })

  it('seals each message to the person and applies it as ingest does', async () => {
    const t = setup()
    testProbes('fixture')
    const identity = generateKeyPair()
    const { as, userId } = await seeded(t, identity)
    const before = await chatOf(t, 'p_demo_carol')
    const at = Date.now() + 1000
    expect(
      await as.action(api.demo.deliver, {
        events: [
          {
            type: 'message',
            portalId: 'p_demo_carol',
            eventId: 'e_live_1',
            networkTs: at,
            from: 'g_demo_carol',
            plaintext: { type: 'text', body: 'live one' },
          },
          {
            type: 'message',
            portalId: 'p_demo_carol',
            eventId: 'e_live_2',
            networkTs: at + 1,
            plaintext: { type: 'text', body: 'my own' },
          },
        ],
      }),
    ).toEqual({ delivered: 2 })
    const after = await chatOf(t, 'p_demo_carol')
    // One from someone else counts as unread; the person's own doesn't. The chat moves up.
    expect(after.unreadCount).toBe(before.unreadCount + 1)
    expect(after.lastMessageAt).toBe(at + 1)
    const stored = await t.run(async (ctx) =>
      (await ctx.db.query('messages').collect()).filter((m) => m.eventId.startsWith('e_live_')),
    )
    expect(stored.map((m) => m.sender)).toEqual([{ ghostId: 'g_demo_carol' }, { self: true }])
    expect(
      openJson<{ body: string }>(stored[0]!.sealed!, identity, {
        kind: 'message',
        ownerUserId: userId,
        objectId: 'e_live_1',
      }).body,
    ).toBe('live one')
    // The chat's preview is the newest.
    const { page } = await as.query(api.chats.list, { paginationOpts: { numItems: 10, cursor: null } })
    const row = page.find((c) => c.portalId === 'p_demo_carol')!
    expect(row.lastMessage?.objectId).toBe('e_live_2')

    // An edit and a deletion, as a bridge host's.
    await as.action(api.demo.deliver, {
      events: [
        {
          type: 'edit',
          portalId: 'p_demo_carol',
          eventId: 'e_live_1_edit',
          targetEventId: 'e_live_1',
          networkTs: at + 2,
          from: 'g_demo_carol',
          plaintext: { type: 'text', body: 'live one, edited' },
        },
        {
          type: 'redaction',
          portalId: 'p_demo_carol',
          targetEventId: 'e_live_2',
          networkTs: at + 3,
        },
      ],
    })
    const [edited, removed] = await t.run(async (ctx) => {
      const all = await ctx.db.query('messages').collect()
      return [all.find((m) => m.eventId === 'e_live_1')!, all.find((m) => m.eventId === 'e_live_2')!]
    })
    expect(
      openJson<{ body: string }>(edited.sealedEdit!, identity, {
        kind: 'message',
        ownerUserId: userId,
        objectId: edited.editEventId!,
      }).body,
    ).toBe('live one, edited')
    expect(removed.redactedAt).toBeTypeOf('number')
  })

  it('reaches only the person’s own fixture chats', async () => {
    const t = setup()
    testProbes('fixture')
    const { as } = await seeded(t, generateKeyPair())
    await expect(
      as.action(api.demo.deliver, {
        events: [
          {
            type: 'message',
            portalId: 'p_not_a_chat',
            eventId: 'e_x',
            networkTs: Date.now(),
            plaintext: { type: 'text', body: 'x' },
          },
        ],
      }),
    ).rejects.toThrow(/doesn’t exist/)
    // Another person's chats are not theirs to deliver to.
    const other = await seeded(t, generateKeyPair())
    await other.as.action(api.demo.deliver, {
      events: [
        {
          type: 'message',
          portalId: 'p_demo_bob',
          eventId: 'e_mine',
          networkTs: Date.now(),
          plaintext: { type: 'text', body: 'x' },
        },
      ],
    })
    const rows = await t.run(async (ctx) =>
      (await ctx.db.query('messages').collect()).filter((m) => m.eventId === 'e_mine'),
    )
    expect(rows).toHaveLength(1)
    expect(rows[0]!.userId).toBe(other.userId)
  })
})
