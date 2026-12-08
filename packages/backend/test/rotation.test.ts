import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import {
  decodeRecoveryKey,
  fromBase64Url,
  generateKeyPair,
  historyAssociatedData,
  historyKey,
  keyId,
  type KeyPair,
  makeCoreKeySetup,
  open,
  openHistory,
  openPrivateKey,
  ready,
  rotationAssociatedData,
  rotationKey,
  sealJson,
  sealPrivateKey,
  toBase64Url,
  unwrapIdentityKey,
} from '@trioditis/crypto'
import { api } from '../convex/_generated/api'
import { enrollFields, resetFields, rotateFields } from '../convex/lib/proofFields'
import { GATEWAY_SECRET, installNetworks, setup, type T } from './setup'
import { coreMode, ISSUER, type Keys, localMode, makeKeys, person, signInCore } from './coreTokens'
import {
  deviceArgs,
  type Device,
  newDevice,
  proof,
  refusal,
  type Signed,
  setUp,
  sign,
  signDevice,
  step,
  unlock,
} from './deviceHelpers'

// Slice 1c (ADR 0016 of the v2 repository, §2–3): the access generation as the person's scope,
// key rotation and how the person's other devices follow it, and a reset behind a fresh
// verification in Core.

let keys: Keys
beforeAll(async () => {
  await ready()
  keys = await makeKeys()
})
beforeEach(() => coreMode(keys))
afterEach(() => localMode())

async function enroll(sam: Signed, identity: KeyPair, device: Device) {
  const fields = enrollFields(deviceArgs(device))
  return await sam.as.mutation(api.devices.enroll, {
    ...deviceArgs(device),
    proof: await proof(sam, identity, 'enroll', fields),
    stepToken: await step(keys, sam.who, 'enroll', fields),
  })
}

/** What a device's key worker sends to rotate from `old` (version `from`) to a new identity. */
function rotation(sam: Signed, old: KeyPair, from: number, fresh = generateKeyPair()) {
  const to = from + 1
  const made = makeCoreKeySetup(fresh.privateKey, { iss: ISSUER, userId: sam.userId, kv: to })
  const salt = crypto.getRandomValues(new Uint8Array(32))
  const rc = { iss: ISSUER, userId: sam.userId, from, to }
  const wrap = sealPrivateKey(fresh.privateKey, rotationKey(old.privateKey, salt, rc), rotationAssociatedData(rc))
  const hc = { iss: ISSUER, userId: sam.userId, kv: from, by: to }
  const history = sealPrivateKey(old.privateKey, historyKey(fresh.privateKey, hc), historyAssociatedData(hc))
  const args = {
    publicKey: made.args.publicKey,
    signingPublicKey: made.args.signingPublicKey,
    recovery: made.args.recovery,
    rotation: { salt: toBase64Url(salt), ...wrap },
    history,
  }
  return { args, fields: rotateFields({ ...args, fromKv: from }), fresh, recoveryText: made.recoveryText, to }
}

async function rotate(sam: Signed, old: KeyPair, from = 1, options: { signer?: KeyPair; newSigner?: KeyPair } = {}) {
  const r = rotation(sam, old, from)
  const { nonce } = await sam.as.mutation(api.keys.challenge, { op: 'rotate' })
  const result = await sam.as.mutation(api.keys.rotate, {
    ...r.args,
    proof: { nonce, signature: sign(sam, options.signer ?? old, 'rotate', nonce, r.fields, from) },
    newSignature: sign(sam, options.newSigner ?? r.fresh, 'rotate', nonce, r.fields, r.to),
    stepToken: await step(keys, sam.who, 'rotate', r.fields),
  })
  return { ...result, ...r }
}

/** What a remaining device does with its unlock's rotations: the identity at the newest version. */
function follow(
  sam: Signed,
  held: KeyPair,
  rotations: { from: number; to: number; salt: string; nonce: string; ct: string }[],
  publicKeys: Uint8Array[],
) {
  let current = held.privateKey
  rotations.forEach((r, i) => {
    const rc = { iss: ISSUER, userId: sam.userId, from: r.from, to: r.to }
    current = openPrivateKey(
      r,
      rotationKey(current, fromBase64Url(r.salt), rc),
      rotationAssociatedData(rc),
      publicKeys[i]!,
    )
  })
  return current
}

async function advance(sam: Signed, device: Device, kv: number) {
  const { nonce } = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId, op: 'advance' })
  return await sam.as.mutation(api.devices.advance, {
    deviceId: device.deviceId,
    nonce,
    signature: await signDevice(sam, device, nonce, kv, 'advance'),
  })
}

describe('the access generation is the person’s scope', () => {
  it('ends every lease at an older generation once any sign-in claims a newer one', async () => {
    const t = setup()
    const who = person()
    const a = await signInCore(t, keys, who)
    const b = await signInCore(t, keys, { sub: who.sub, sid: person().sid })
    expect(await b.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-in' })
    // Core raised it (a role change, say); sign-in A's next token carries it.
    const a1 = await signInCore(t, keys, a.who, { gen: 1 })
    expect(await a1.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-in' })
    // A's own older token reaches nothing either (its lease moved on).
    expect(await a.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-out' })
    // Sign-in B's lease is still at 0: refused on reads, writes and claims, until B claims gen 1.
    expect(await b.as.query(api.coreIdentity.viewer, {})).toEqual({ state: 'signed-out', reason: 'older generation' })
    expect(await refusal(b.as.mutation(api.keys.challenge, { op: 'setup' }))).not.toBe('accepted')
    expect(await refusal(signInCore(t, keys, b.who))).toBe('older generation')
    const b1 = await signInCore(t, keys, b.who, { gen: 1 })
    expect(await b1.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-in' })
  })
})

/** A chat of the person's on a connected login, as the gateway and a bridge would make it. */
async function chatOf(t: T, userId: string) {
  await installNetworks(t)
  await t.mutation(api.gateway.ingest, {
    secret: GATEWAY_SECRET,
    hostId: 'whatsapp-1',
    network: 'whatsapp',
    events: [{ seq: 1, type: 'loginState', userId, loginId: 'login_h', at: Date.now(), state: 'CONNECTED' }],
  })
  return await t.run(
    async (ctx) =>
      await ctx.db.insert('chats', {
        userId,
        network: 'whatsapp',
        loginId: 'login_h',
        portalId: 'portal_h',
        kind: 'dm',
        lastMessageAt: 0,
        unreadCount: 0,
        pinned: false,
        archived: false,
        view: 'inbox',
      }),
  )
}

describe('rotation', () => {
  it('makes a new identity and recovery key; remaining devices follow it, a revoked one can’t', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const [a, b, c] = [await newDevice('A'), await newDevice('B'), await newDevice('C')]
    const made = await setUp(keys, sam, a)
    await enroll(sam, made.identity, b)
    await enroll(sam, made.identity, c)
    await sam.as.mutation(api.devices.revoke, {
      deviceId: c.deviceId,
      proof: await proof(sam, made.identity, 'revoke', [c.deviceId]),
      stepToken: await step(keys, sam.who, 'revoke', [c.deviceId]),
    })

    const r = await rotate(sam, made.identity)
    expect(r).toMatchObject({ kv: 2 })
    const identity = await sam.as.query(api.keys.identity, {})
    expect(identity).toMatchObject({ state: 'ready', kv: 2, publicKey: r.args.publicKey })
    // One backup: the new recovery key's, which opens the new identity; the old one is gone.
    expect(identity.backups).toHaveLength(1)
    const opened = unwrapIdentityKey(
      identity.backups[0]!,
      decodeRecoveryKey(r.recoveryText),
      { iss: ISSUER, userId: sam.userId, kv: 2, kind: 'recovery' },
      r.fresh.publicKey,
    )
    expect(opened.privateKey).toEqual(r.fresh.privateKey)

    // B unlocks with its copy at version 1, gets the rotation, and follows it.
    const unlocked = await unlock(keys, sam, b, 1)
    expect(unlocked).toMatchObject({ kv: 1 })
    expect(unlocked.rotations).toHaveLength(1)
    expect(follow(sam, made.identity, unlocked.rotations, [r.fresh.publicKey])).toEqual(r.fresh.privateKey)
    // Only an active device's unlock gives the salt: C, revoked, gets nothing.
    expect(await refusal(unlock(keys, sam, c, 1))).toBe('deviceRevoked')
    // B moves to version 2; an unlock may still name 1 (its new copy not kept yet), not 3.
    expect(await advance(sam, b, 2)).toEqual({ kv: 2 })
    expect((await unlock(keys, sam, b, 2)).rotations).toEqual([])
    expect((await unlock(keys, sam, b, 1)).rotations).toHaveLength(1)
    expect(await refusal(unlock(keys, sam, b, 3))).toBe('deviceRevoked')
    // The history wrap gives the old identity to whoever holds the new one (keys.history, public).
    const history = await sam.as.query(api.keys.history, {})
    expect(history).toHaveLength(1)
    expect(history[0]).toMatchObject({ kv: 1, by: 2, publicKey: toBase64Url(made.identity.publicKey) })
    const hc = { iss: ISSUER, userId: sam.userId, kv: 1, by: 2 }
    expect(
      openPrivateKey(
        history[0]!,
        historyKey(r.fresh.privateKey, hc),
        historyAssociatedData(hc),
        made.identity.publicKey,
      ),
    ).toEqual(made.identity.privateKey)

    // A second rotation, from 2: a device still at 1 follows both.
    const again = await rotate(sam, r.fresh, 2)
    const both = await unlock(keys, sam, a, 1)
    expect(both.rotations.map((x) => [x.from, x.to])).toEqual([
      [1, 2],
      [2, 3],
    ])
    expect(follow(sam, made.identity, both.rotations, [r.fresh.publicKey, again.fresh.publicKey])).toEqual(
      again.fresh.privateKey,
    )
    // Proofs by the old SK fail now.
    expect(await refusal(proof(sam, r.fresh, 'enroll', ['x']).then(() => enroll(sam, r.fresh, b)))).not.toBe('accepted')
  })

  it('needs the old SK, the new SK, a rotate step token for exactly its arguments, and core mode', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const made = await setUp(keys, sam, await newDevice())
    const stranger = generateKeyPair()
    // A stolen session without the identity can't rotate it.
    expect(await refusal(rotate(sam, made.identity, 1, { signer: stranger }))).toBe('signature')
    // The new key must be one the device holds.
    expect(await refusal(rotate(sam, made.identity, 1, { newSigner: stranger }))).toBe('new signature')
    const r = rotation(sam, made.identity, 1)
    const attempt = async (stepToken: string, args = r.args) => {
      const { nonce } = await sam.as.mutation(api.keys.challenge, { op: 'rotate' })
      return await refusal(
        sam.as.mutation(api.keys.rotate, {
          ...args,
          proof: {
            nonce,
            signature: sign(sam, made.identity, 'rotate', nonce, rotateFields({ ...args, fromKv: 1 }), 1),
          },
          newSignature: sign(sam, r.fresh, 'rotate', nonce, rotateFields({ ...args, fromKv: 1 }), 2),
          stepToken,
        }),
      )
    }
    expect(await attempt(await step(keys, sam.who, 'rotate', [...r.fields, 'x']))).toBe('ctx')
    expect(await attempt(await step(keys, sam.who, 'revoke', r.fields))).toBe('op')
    const short = { ...r.args, rotation: { ...r.args.rotation, salt: toBase64Url(new Uint8Array(16)) } }
    expect(await attempt(await step(keys, sam.who, 'rotate', rotateFields({ ...short, fromKv: 1 })), short)).toBe(
      'salt',
    )
    const same = { ...r.args, publicKey: toBase64Url(made.identity.publicKey) }
    expect(await attempt(await step(keys, sam.who, 'rotate', rotateFields({ ...same, fromKv: 1 })), same)).toBe(
      'not a new identity',
    )
    expect((await sam.as.query(api.keys.identity, {})).kv).toBe(1)
    localMode()
    expect(
      await refusal(
        t.mutation(api.keys.rotate, {
          ...r.args,
          proof: { nonce: 'n', signature: 's' },
          newSignature: 's',
          stepToken: 's',
        }),
      ),
    ).toBe('notAvailable')
  })
})

describe('history after rotation', () => {
  it('reads what was sealed to an older identity through public functions only, newest identity in hand', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const made = await setUp(keys, sam, await newDevice('A'))
    const chatId = await chatOf(t, sam.userId)
    // A message at version 1: its stored copy is sealed to the identity of then. (Written as a
    // bridge host's would be: core mode queues no send of the backend's own, phase 3 slice 3b.)
    const clientMessageId = 'client-message-history-0001'
    const context = { kind: 'message' as const, ownerUserId: sam.userId, objectId: clientMessageId }
    await t.run(async (ctx) => {
      await ctx.db.insert('messages', {
        userId: sam.userId,
        chatId,
        network: 'whatsapp',
        eventId: `pending:${clientMessageId}`,
        networkTs: 1,
        sortKey: '0000000000001',
        sender: { self: true },
        sealed: sealJson({ text: 'before the rotations' }, [made.identity], context),
        sealedObjectId: clientMessageId,
        historical: false,
        clientMessageId,
        delivery: 'queued',
      })
    })
    // Two rotations: 1 → 2 → 3. The device keeps only the newest identity.
    const second = await rotate(sam, made.identity, 1)
    const third = await rotate(sam, second.fresh, 2)
    const identity = await sam.as.query(api.keys.identity, {})
    expect(identity).toMatchObject({ kv: 3, publicKey: toBase64Url(third.fresh.publicKey) })

    // Everything from here is what a client sees: keys.history and messages.list.
    const history = await sam.as.query(api.keys.history, {})
    expect(history.map((h) => [h.kv, h.by])).toEqual([
      [2, 3],
      [1, 2],
    ])
    const older = openHistory({ privateKey: third.fresh.privateKey, kv: identity.kv }, history, {
      iss: ISSUER,
      userId: sam.userId,
    })
    expect(older.map((k) => toBase64Url(k.publicKey))).toEqual([
      toBase64Url(second.fresh.publicKey),
      toBase64Url(made.identity.publicKey),
    ])
    const page = await sam.as.query(api.messages.list, { chatId, paginationOpts: { numItems: 10, cursor: null } })
    const sealedCopy = page.page.find((m) => m.clientMessageId === clientMessageId)?.sealed
    if (!sealedCopy) throw new Error('the copy isn’t listed')
    const copy = { sealed: sealedCopy }
    const kids = new Set(copy.sealed.keys.map((k) => k.kid))
    const opener = older.find((k) => kids.has(keyId(k.publicKey)))!
    expect(JSON.parse(new TextDecoder().decode(open(copy.sealed, opener, context)))).toEqual({
      text: 'before the rotations',
    })
    // The newest identity alone can't open it.
    expect(() => open(copy.sealed, third.fresh, context)).toThrow()

    // Another person's sign-in gets their own (empty) history, never Sam's.
    const kim = await signInCore(t, keys)
    expect(await kim.as.query(api.keys.history, {})).toEqual([])
  })

  it('is empty before a rotation', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    await setUp(keys, sam, await newDevice('A'))
    expect(await sam.as.query(api.keys.history, {})).toEqual([])
  })
})

describe('reset', () => {
  async function reset(t: T, sam: Signed, claims: Record<string, unknown>, device?: Device) {
    const fresh = generateKeyPair()
    const made = makeCoreKeySetup(fresh.privateKey, { iss: ISSUER, userId: sam.userId, kv: 2 })
    const args = { ...made.args, ...(device ? { device: deviceArgs(device) } : {}) }
    const fields = resetFields({ ...args, fromKv: 1 })
    const now = Math.floor(Date.now() / 1000)
    const result = await sam.as.mutation(api.keys.reset, {
      ...args,
      proof: await proof(sam, fresh, 'reset', fields, 1),
      stepToken: await step(keys, sam.who, 'reset', fields, { auth_time: now, ...claims }),
    })
    return { ...result, fresh, recoveryText: made.recoveryText }
  }

  it('needs a fresh verification in Core: amr, and auth_time within 2 minutes', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    await setUp(keys, sam, await newDevice())
    const now = Math.floor(Date.now() / 1000)
    expect(await refusal(reset(t, sam, {}))).toBe('amr')
    expect(await refusal(reset(t, sam, { amr: ['otp'] }))).toBe('amr')
    expect(await refusal(reset(t, sam, { amr: 'pwd' }))).toBe('amr')
    expect(await refusal(reset(t, sam, { amr: ['pwd'], auth_time: now - 3 * 60 }))).toBe('auth_time')
    expect((await sam.as.query(api.keys.identity, {})).kv).toBe(1)
    expect(await reset(t, sam, { amr: ['pwd'], auth_time: now - 60 })).toMatchObject({ kv: 2 })
  })

  it('starts a new identity: every device revoked, every old backup, rotation and history gone', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const [a, b] = [await newDevice('A'), await newDevice('B')]
    const made = await setUp(keys, sam, a)
    const rotated = await rotate(sam, made.identity)
    expect(rotated.kv).toBe(2)
    await unlock(keys, sam, a, 1)
    const fresh = generateKeyPair()
    const m = makeCoreKeySetup(fresh.privateKey, { iss: ISSUER, userId: sam.userId, kv: 3 })
    const args = { ...m.args, device: deviceArgs(b) }
    const fields = resetFields({ ...args, fromKv: 2 })
    const result = await sam.as.mutation(api.keys.reset, {
      ...args,
      proof: await proof(sam, fresh, 'reset', fields, 2),
      stepToken: await step(keys, sam.who, 'reset', fields, { amr: ['pwd'], auth_time: Math.floor(Date.now() / 1000) }),
    })
    expect(result).toMatchObject({ kv: 3 })
    expect(result.share).toMatch(/^[A-Za-z0-9_-]{43}$/)
    expect(await refusal(unlock(keys, sam, a, 2))).toBe('deviceRevoked')
    expect((await unlock(keys, sam, b, 3)).rotations).toEqual([])
    const rows = await t.run(async (ctx) => ({
      rotations: await ctx.db.query('identityRotations').collect(),
      history: await ctx.db.query('identityHistory').collect(),
      backups: await ctx.db.query('keyBackups').collect(),
    }))
    expect(rows.rotations).toEqual([])
    expect(rows.history).toEqual([])
    expect(await sam.as.query(api.keys.history, {})).toEqual([])
    expect(rows.backups).toHaveLength(1)
    expect((await sam.as.query(api.keys.identity, {})).publicKey).toBe(toBase64Url(fresh.publicKey))
  })

  it('isn’t for someone with no identity yet (that is setup)', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    expect(await refusal(reset(t, sam, { amr: ['pwd'] }))).toBe('noIdentity')
  })
})
