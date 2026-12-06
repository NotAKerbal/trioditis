import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { ready as cryptoReady, toBase64Url } from '@trioditis/crypto'
import { sha256 } from '@noble/hashes/sha2.js'
import { api, internal } from '../convex/_generated/api'
import { credentialHash } from '../convex/restore'
import { setup, type T } from './setup'
import { coreMode, type Keys, localMode, makeKeys, mint, signInCore } from './coreTokens'
import { newDevice, refusal, setUp, step, unlock } from './deviceHelpers'

// A restore in core mode (ADR 0016 of the v2 repository, §3, steps 4, 5 and 7; slice 1c): the
// epoch every verifier reads, `restore.afterRestore` discarding every lease, token row,
// challenge and ticket and invalidating every device share, passkey wraps deleted only on a
// complete snapshot, and the check that nothing from before the restore works.

let keys: Keys
beforeAll(async () => {
  await cryptoReady()
  keys = await makeKeys()
})
beforeEach(() => coreMode(keys))
afterEach(() => localMode())

type Snapshot = { format: 1; takenAt: number; complete: boolean; people: { sub: string; cred: string[] }[] }

async function runAfterRestore(t: T, rep: number, snapshot: Snapshot) {
  let next: { phase: string | null; cursor: string | null } = { phase: 'leases', cursor: null }
  let deleted = 0
  for (let calls = 0; next.phase !== null; calls++) {
    if (calls > 200) throw new Error('afterRestore never finished')
    const r = await t.mutation(internal.restore.afterRestore, {
      rep,
      snapshot,
      phase: next.phase as 'leases',
      cursor: next.cursor,
    })
    deleted += r.deleted
    next = r
  }
  return deleted
}

const credential = (n: number) => toBase64Url(Uint8Array.from([n, 1, 2, 3, 4, 5, 6, 7, 8, 9]))

async function passkeyWrap(t: T, userId: string, credentialId: string) {
  await t.run(async (ctx) => {
    await ctx.db.insert('keyBackups', {
      userId,
      kid: 'k',
      kind: 'passkey',
      nonce: 'n'.repeat(32),
      ct: 'c'.repeat(64),
      credentialId,
      prfSalt: 's'.repeat(43),
      revision: 9,
      createdAt: Date.now(),
    })
  })
}

describe('after a restore', () => {
  it('names a credential as Core does: SHA-256, its first 16 bytes, base64url', () => {
    const id = credential(1)
    const bytes = Uint8Array.from(atob(id.replaceAll('-', '+').replaceAll('_', '/')), (c) => c.charCodeAt(0))
    expect(credentialHash(id)).toBe(toBase64Url(sha256(bytes).subarray(0, 16)))
  })

  it('reports the epoch the functions read, as the verifier’s acknowledgment', async () => {
    const t = setup()
    expect(await t.query(internal.coreIdentity.epoch, {})).toBe(1)
    coreMode(keys, 7)
    expect(await t.query(internal.coreIdentity.epoch, {})).toBe(7)
  })

  it('runs only for the current epoch, and only in core mode', async () => {
    const t = setup()
    const snapshot: Snapshot = { format: 1, takenAt: 0, complete: true, people: [] }
    expect(await refusal(t.mutation(internal.restore.afterRestore, { rep: 2, snapshot }))).toBe('epoch')
    localMode()
    expect(await refusal(t.mutation(internal.restore.afterRestore, { rep: 1, snapshot }))).toBe('notAvailable')
  })

  it('discards every lease, token row, challenge and share; nothing from before works', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const kim = await signInCore(t, keys)
    const device = await newDevice()
    await setUp(keys, sam, device)
    await unlock(keys, sam, device, 1)
    await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    await kim.as.mutation(api.keys.challenge, { op: 'setup' })
    // A step token fetched before the restore, not yet used.
    const oldStep = await step(keys, sam.who, 'unlock', [device.deviceId])
    // Each member's passkey wraps: one for a credential Core still has, one for one it doesn't.
    const members = await t.run(async (ctx) => await ctx.db.query('members').collect())
    const samMember = members.find((m) => m.identitySubject === sam.who.sub)!
    await passkeyWrap(t, samMember.userId, credential(1))
    await passkeyWrap(t, samMember.userId, credential(2))

    // Step 4: the epoch moved (the deployment's setting); every verifier reads 2.
    coreMode(keys, 2)
    expect(await t.query(internal.coreIdentity.epoch, {})).toBe(2)
    // Before step 5 the old leases already reach nothing: their rep is old.
    expect(await sam.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-out' })

    // Step 5 with an incomplete snapshot: every wrap is kept.
    const incomplete: Snapshot = { format: 1, takenAt: Date.now(), complete: false, people: [] }
    expect(await runAfterRestore(t, 2, incomplete)).toBe(0)
    const kept = await t.run(async (ctx) => await ctx.db.query('keyBackups').collect())
    expect(kept.filter((b) => b.kind === 'passkey')).toHaveLength(2)
    // Step 7's check: nothing left from before.
    expect(await t.query(internal.restore.restoreCheck, {})).toEqual({
      rep: 2,
      leases: 0,
      leaseTokens: 0,
      challenges: 0,
      shares: 0,
      tickets: 0,
      unsettled: 0,
    })
    const devices = await t.run(async (ctx) => await ctx.db.query('devices').collect())
    expect(devices.every((d) => !d.share && d.revokedAt)).toBe(true)

    // With a complete snapshot: only the wrap for the credential Core no longer has goes.
    const complete: Snapshot = {
      format: 1,
      takenAt: Date.now(),
      complete: true,
      people: [{ sub: sam.who.sub, cred: [credentialHash(credential(1))] }],
    }
    expect(await runAfterRestore(t, 2, complete)).toBe(1)
    const after = await t.run(async (ctx) => await ctx.db.query('keyBackups').collect())
    expect(after.filter((b) => b.kind === 'passkey').map((b) => b.credentialId)).toEqual([credential(1)])

    // Old tokens: a session token of rep 1 can't be claimed; an old step token can't be used;
    // the old share isn't released (the device is revoked: it recovers by the recovery key).
    expect(await refusal(signInCore(t, keys, sam.who))).toBe('restore epoch')
    const fresh = await signInCore(t, keys, sam.who, { rep: 2 })
    expect(await refusal(fresh.as.mutation(api.devices.challenge, { deviceId: device.deviceId }))).toBe('deviceRevoked')
    expect(
      await refusal(
        fresh.as.mutation(api.devices.unlock, {
          deviceId: device.deviceId,
          nonce: 'n'.repeat(43),
          signature: 's'.repeat(86),
          stepToken: oldStep,
        }),
      ),
    ).toBe('not the live lease')
    const staleStep = (await mint(keys, { kind: 'step', person: sam.who, claims: { rep: 1 } })).token
    expect(
      await refusal(fresh.as.mutation(api.coreIdentity.probeStep, { token: staleStep, op: 'unlock', ctx: 'x' })),
    ).not.toBe('accepted')
  })
})
