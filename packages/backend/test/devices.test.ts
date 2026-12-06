import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { ed25519 } from '@noble/curves/ed25519.js'
import {
  decodeRecoveryKey,
  encodeRecoveryKey,
  fromBase64Url,
  generateKeyPair,
  makeCoreKeySetup,
  ready,
  signingKeyPair,
  signProof,
  stepContext,
  toBase64Url,
  unlockMessage,
  unwrapIdentityKey,
  type KeyPair,
} from '@trioditis/crypto'
import { api } from '../convex/_generated/api'
import { MAX_DEVICES } from '../convex/keys'
import { stepContext as serverStepContext } from '../convex/lib/proof'
import { deviceIdFields, enrollFields, setupFields } from '../convex/lib/proofFields'
import { setup, type T } from './setup'
import { coreMode, ISSUER, type Keys, localMode, makeKeys, mint, person, type Person, signInCore } from './coreTokens'

// Keys, setup, recovery and trusted devices in core mode (ADR 0016 of the v2 repository, §3,
// slice 1b): setup with a recovery wrap and no password, behind a recent `setup` step token;
// devices enrolled with an SK proof and unlocked by their `K_sig`, each challenge used once for
// its own lease, device and operation; revocation; nobody reaches another member's devices.

let keys: Keys
beforeAll(async () => {
  await ready()
  keys = await makeKeys()
})
beforeEach(() => coreMode(keys))
afterEach(() => localMode())

type Signed = Awaited<ReturnType<typeof signInCore>>

const reason = (error: unknown) => {
  const data = (error as { data?: { code?: string; reason?: string } }).data
  return data?.reason ?? data?.code ?? String(error)
}
async function refusal(promise: Promise<unknown>) {
  try {
    await promise
  } catch (error) {
    return reason(error)
  }
  return 'accepted'
}

/** A step token for `who`'s sign-in, for `op` on `fields`. */
async function step(who: Person, op: string, fields: readonly (string | number | null)[], claims = {}) {
  return (await mint(keys, { kind: 'step', person: who, claims: { op, ctx: stepContext(op, fields), ...claims } }))
    .token
}

/** A browser's device keys: `K_sig` non-extractable, as the shell's key worker makes them. */
async function newDevice(label = 'Chrome on Linux') {
  const pair = (await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, false, [
    'sign',
    'verify',
  ])) as CryptoKeyPair
  const raw = new Uint8Array(await crypto.subtle.exportKey('raw', pair.publicKey))
  return {
    deviceId: toBase64Url(crypto.getRandomValues(new Uint8Array(16))),
    sigPublicKey: toBase64Url(raw),
    label,
    kSig: pair.privateKey,
  }
}
type Device = Awaited<ReturnType<typeof newDevice>>
const deviceArgs = ({ deviceId, sigPublicKey, label }: Device) => ({ deviceId, sigPublicKey, label })

/** An SK proof for `op` over `fields`, from `sam`'s lease. */
async function proof(sam: Signed, identity: KeyPair, op: string, fields: readonly (string | number | null)[]) {
  const { nonce } = await sam.as.mutation(api.keys.challenge, { op })
  const context = { iss: ISSUER, userId: sam.userId, sid: sam.who.sid, op, kv: 1 }
  return { nonce, signature: signProof(signingKeyPair(identity.privateKey), context, fromBase64Url(nonce), fields) }
}

/** The first device's setup: the identity, its recovery wrap, and this device if trusted. */
async function setUp(sam: Signed, device?: Device, identity = generateKeyPair(), claims = {}) {
  const made = makeCoreKeySetup(identity.privateKey, { iss: ISSUER, userId: sam.userId, kv: 1 })
  const args = { ...made.args, ...(device ? { device: deviceArgs(device) } : {}) }
  const fields = setupFields(args)
  const result = await sam.as.mutation(api.keys.setup, {
    ...args,
    proof: await proof(sam, identity, 'setup', fields),
    stepToken: await step(sam.who, 'setup', fields, claims),
  })
  return { ...result, identity, recoveryText: made.recoveryText, args }
}

/** `K_sig`'s signature over the unlock message for `nonce`. */
async function signUnlock(sam: Signed, device: Device, nonce: string, sid = sam.who.sid) {
  const message = unlockMessage(
    { iss: ISSUER, userId: sam.userId, sid, deviceId: device.deviceId, kv: 1, op: 'unlock' },
    fromBase64Url(nonce),
  )
  const signature = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, device.kSig, Uint8Array.from(message))
  return toBase64Url(new Uint8Array(signature))
}

async function unlock(sam: Signed, device: Device) {
  const { nonce } = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
  return await sam.as.mutation(api.devices.unlock, {
    deviceId: device.deviceId,
    nonce,
    signature: await signUnlock(sam, device, nonce),
    stepToken: await step(sam.who, 'unlock', deviceIdFields(device.deviceId)),
  })
}

async function enroll(sam: Signed, identity: KeyPair, device: Device) {
  const fields = enrollFields(deviceArgs(device))
  return await sam.as.mutation(api.devices.enroll, {
    ...deviceArgs(device),
    proof: await proof(sam, identity, 'enroll', fields),
    stepToken: await step(sam.who, 'enroll', fields),
  })
}

async function revoke(sam: Signed, identity: KeyPair, deviceId: string) {
  return await sam.as.mutation(api.devices.revoke, {
    deviceId,
    proof: await proof(sam, identity, 'revoke', deviceIdFields(deviceId)),
    stepToken: await step(sam.who, 'revoke', deviceIdFields(deviceId)),
  })
}

async function dump(t: T) {
  return await t.run(async (ctx) => {
    const tables = ['members', 'keyBackups', 'keyChallenges', 'proofChallenges', 'devices', 'auditLog'] as const
    const out: Record<string, unknown[]> = {}
    for (const table of tables) out[table] = await ctx.db.query(table).collect()
    return JSON.stringify(out)
  })
}

describe('setup in core mode', () => {
  it('commits the recovery wrap alone, no password, ready with or without a trusted device', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    expect((await sam.as.query(api.keys.identity, {})).state).toBe('none')
    // Unticked: no device, and still ready (a memory-only page).
    const made = await setUp(sam)
    expect(made).toMatchObject({ kv: 1, stored: ['recovery'], share: null })
    const identity = await sam.as.query(api.keys.identity, {})
    expect(identity).toMatchObject({ state: 'ready', kv: 1, signingPublicKey: made.args.signingPublicKey })
    expect(identity.backups.map((b) => b.kind)).toEqual(['recovery'])
    expect(await sam.as.query(api.devices.list, {})).toEqual([])
    // The recovery key the page showed opens what was committed.
    const opened = unwrapIdentityKey(
      identity.backups[0]!,
      decodeRecoveryKey(made.recoveryText),
      { iss: ISSUER, userId: sam.userId, kv: 1, kind: 'recovery' },
      made.identity.publicKey,
    )
    expect(opened.privateKey).toEqual(made.identity.privateKey)

    // Ticked: the device enrolled in the same transaction, its share returned.
    const alex = await signInCore(t, keys)
    const device = await newDevice()
    const withDevice = await setUp(alex, device)
    expect(withDevice.share).toMatch(/^[A-Za-z0-9_-]{43}$/)
    expect(await alex.as.query(api.devices.list, {})).toMatchObject([{ deviceId: device.deviceId, revokedAt: null }])
  })

  it('needs a setup step token for exactly these arguments, from a sign-in in the last 10 minutes', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const identity = generateKeyPair()
    const made = makeCoreKeySetup(identity.privateKey, { iss: ISSUER, userId: sam.userId, kv: 1 })
    const fields = setupFields(made.args)
    expect(serverStepContext('setup', fields)).toBe(stepContext('setup', fields))
    const now = Math.floor(Date.now() / 1000)
    const attempt = async (stepToken?: string, extra = {}) =>
      await refusal(
        sam.as.mutation(api.keys.setup, {
          ...made.args,
          ...extra,
          proof: await proof(sam, identity, 'setup', fields),
          ...(stepToken === undefined ? {} : { stepToken }),
        }),
      )
    expect(await attempt()).toBe('step token')
    expect(await attempt(await step(sam.who, 'setup', [...fields, 'other']))).toBe('ctx')
    expect(await attempt(await step(sam.who, 'enroll', fields))).toBe('op')
    expect(await attempt(await step(person(), 'setup', fields))).toBe('not the live lease')
    expect(await attempt(await step(sam.who, 'setup', fields, { auth_time: now - 11 * 60 }))).toBe('auth_time')
    const password = {
      nonce: 'n'.repeat(32),
      ct: 'c'.repeat(64),
      params: { alg: 'argon2id13' as const, salt: 's'.repeat(22), opslimit: 3, memlimit: 64 << 20 },
    }
    expect(await attempt(await step(sam.who, 'setup', fields), { password })).toBe('invalid')
    expect((await sam.as.query(api.keys.identity, {})).state).toBe('none')
    expect(
      await sam.as.mutation(api.keys.setup, {
        ...made.args,
        proof: await proof(sam, identity, 'setup', fields),
        stepToken: await step(sam.who, 'setup', fields, { auth_time: now - 9 * 60 }),
      }),
    ).toMatchObject({ stored: ['recovery'] })
  })

  it('keeps one key when two tabs set up at once, and the loser learns it', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const [a, b] = [generateKeyPair(), generateKeyPair()]
    const results = await Promise.allSettled([setUp(sam, await newDevice(), a), setUp(sam, await newDevice(), b)])
    const won = results.filter((r) => r.status === 'fulfilled')
    expect(won).toHaveLength(1)
    const lost = results.find((r) => r.status === 'rejected') as PromiseRejectedResult
    expect(reason(lost.reason)).toBe('identityExists')
    const winner = (won[0] as PromiseFulfilledResult<Awaited<ReturnType<typeof setUp>>>).value
    const identity = await sam.as.query(api.keys.identity, {})
    expect(identity.publicKey).toBe(toBase64Url(winner.identity.publicKey))
    expect(identity.backups).toHaveLength(1)
    expect(identity.backups[0]!.ct).toBe(winner.args.recovery.ct)
    // One device: the winner's.
    expect(await sam.as.query(api.devices.list, {})).toHaveLength(1)
  })

  it('refuses what core mode doesn’t offer: password and passkey backups, legacy proofs', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const fake = { nonce: 'n'.repeat(43), signature: 's'.repeat(86) }
    expect(
      await refusal(
        sam.as.mutation(api.keys.putBackup, {
          kind: 'recovery',
          nonce: 'n',
          ct: 'c',
          proof: fake,
          expectedRevision: 0,
        }),
      ),
    ).toBe('notInCoreMode')
    expect(await refusal(sam.as.mutation(api.keys.removePasskey, { credentialId: 'x', proof: fake }))).toBe(
      'notInCoreMode',
    )
    expect(await refusal(sam.as.mutation(api.keys.legacyChallenge, { signingPublicKey: 'x' }))).toBe('notInCoreMode')
  })
})

describe('trusted devices', () => {
  it('release a share only to the device’s own K_sig, and the share opens nothing alone', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const device = await newDevice()
    const made = await setUp(sam, device)
    expect(await unlock(sam, device)).toEqual({ rotations: [], share: made.share, kv: 1 })

    // A token holder without the device's K_sig gets no share: another key, garbage, nothing.
    const other = await newDevice()
    const attempt = async (sign: (nonce: string) => Promise<string>) => {
      const { nonce } = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
      return await refusal(
        sam.as.mutation(api.devices.unlock, {
          deviceId: device.deviceId,
          nonce,
          signature: await sign(nonce),
          stepToken: await step(sam.who, 'unlock', deviceIdFields(device.deviceId)),
        }),
      )
    }
    expect(await attempt((nonce) => signUnlock(sam, other, nonce))).toBe('signature')
    expect(await attempt(async () => toBase64Url(new Uint8Array(64)))).toBe('signature')
    expect(await attempt(async () => '')).toBe('signature')
    // An SK signature is no K_sig signature.
    expect(
      await attempt(async (nonce) =>
        toBase64Url(
          ed25519.sign(
            unlockMessage(
              { iss: ISSUER, userId: sam.userId, sid: sam.who.sid, deviceId: device.deviceId, kv: 1, op: 'unlock' },
              fromBase64Url(nonce),
            ),
            signingKeyPair(made.identity.privateKey).privateKey.subarray(0, 32),
          ),
        ),
      ),
    ).toBe('signature')
    // And without an unlock step token for this device, nothing either.
    const { nonce } = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    const signature = await signUnlock(sam, device, nonce)
    for (const stepToken of [
      await step(sam.who, 'unlock', deviceIdFields(other.deviceId)),
      await step(sam.who, 'enroll', deviceIdFields(device.deviceId)),
    ]) {
      expect(
        await refusal(sam.as.mutation(api.devices.unlock, { deviceId: device.deviceId, nonce, signature, stepToken })),
      ).toMatch(/ctx|op/)
    }
  })

  it('use a challenge once, for its own lease, device and operation, also under concurrent retries', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const device = await newDevice()
    const second = await newDevice('Firefox on Linux')
    const made = await setUp(sam, device)
    await enroll(sam, made.identity, second)
    const unlockWith = async (as: Signed, nonce: string, dev = device, signer = dev, sid = as.who.sid) =>
      await refusal(
        as.as.mutation(api.devices.unlock, {
          deviceId: dev.deviceId,
          nonce,
          signature: await signUnlock(as, signer, nonce, sid),
          stepToken: await step(as.who, 'unlock', deviceIdFields(dev.deviceId)),
        }),
      )

    // Once.
    const { nonce } = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    expect(await unlockWith(sam, nonce)).toBe('accepted')
    expect(await unlockWith(sam, nonce)).toBe('challenge used or unknown')
    // For its own device.
    const forSecond = await sam.as.mutation(api.devices.challenge, { deviceId: second.deviceId })
    expect(await unlockWith(sam, forSecond.nonce, device)).toBe('challenge for another deviceId')
    // For its own operation: an SK challenge isn't a device's.
    const enrollChallenge = await sam.as.mutation(api.keys.challenge, { op: 'enroll' })
    expect(await unlockWith(sam, enrollChallenge.nonce)).toBe('challenge for another kind')
    // For its own lease: another sign-in of the same person, and the same sign-in's lease moved on.
    const otherSignIn = await signInCore(t, keys, { sub: sam.who.sub, sid: `${sam.who.sid.slice(0, 21)}x` })
    const fromOther = await otherSignIn.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    expect(await unlockWith(sam, fromOther.nonce, device, device, otherSignIn.who.sid)).toBe(
      'challenge for another sid',
    )
    const before = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    await new Promise((resolve) => setTimeout(resolve, 1100))
    const newer = await signInCore(t, keys, sam.who)
    expect(newer.version).toBeGreaterThan(sam.version)
    expect(await unlockWith(newer, before.nonce)).toBe('challenge for another leaseVersion')

    // Concurrent retries with one challenge: one share.
    const { nonce: once } = await newer.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    const signature = await signUnlock(newer, device, once)
    const tries = await Promise.all(
      Array.from({ length: 8 }, async () =>
        refusal(
          newer.as.mutation(api.devices.unlock, {
            deviceId: device.deviceId,
            nonce: once,
            signature,
            stepToken: await step(newer.who, 'unlock', deviceIdFields(device.deviceId)),
          }),
        ),
      ),
    )
    expect(tries.filter((r) => r === 'accepted')).toHaveLength(1)
    // And concurrent retries of one step token and one challenge: one share.
    const { nonce: again } = await newer.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    const sameStep = await step(newer.who, 'unlock', deviceIdFields(device.deviceId))
    const sameSignature = await signUnlock(newer, device, again)
    const retries = await Promise.all(
      Array.from({ length: 8 }, () =>
        refusal(
          newer.as.mutation(api.devices.unlock, {
            deviceId: device.deviceId,
            nonce: again,
            signature: sameSignature,
            stepToken: sameStep,
          }),
        ),
      ),
    )
    expect(retries.filter((r) => r === 'accepted')).toHaveLength(1)
    expect(
      await t.run(async (ctx) => (await ctx.db.query('proofChallenges').collect()).map((r) => r.nonce)),
    ).not.toContain(once)
  })

  it('enroll a clean browser after the recovery key opens the identity there', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const made = await setUp(sam)
    // The clean browser: the recovery wrap from the identity, opened by the typed key.
    const later = await signInCore(t, keys, { sub: sam.who.sub, sid: `${sam.who.sid.slice(0, 21)}y` })
    const { backups, publicKey } = await later.as.query(api.keys.identity, {})
    const opened = unwrapIdentityKey(
      backups[0]!,
      decodeRecoveryKey(made.recoveryText.toLowerCase().replaceAll('-', ' ')),
      { iss: ISSUER, userId: later.userId, kv: 1, kind: 'recovery' },
      fromBase64Url(publicKey!),
    )
    const device = await newDevice('Safari on Mac')
    const { share } = await enroll(later, opened, device)
    expect(share).toMatch(/^[A-Za-z0-9_-]{43}$/)
    expect((await unlock(later, device)).share).toBe(share)
    // Enrolling needs the identity's own SK: another key's proof is refused.
    expect(await refusal(enroll(later, generateKeyPair(), await newDevice()))).toBe('signature')
    // A device id is never taken over.
    const clash = { ...(await newDevice()), deviceId: device.deviceId }
    expect(await refusal(enroll(later, opened, clash))).toBe('device exists')
    expect(encodeRecoveryKey(decodeRecoveryKey(made.recoveryText))).toBe(made.recoveryText)
  })

  it('cap active devices per person', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const made = await setUp(sam)
    for (let i = 0; i < MAX_DEVICES; i++) await enroll(sam, made.identity, await newDevice())
    expect(await refusal(enroll(sam, made.identity, await newDevice()))).toBe('tooManyDevices')
    const [first] = await sam.as.query(api.devices.list, {})
    await revoke(sam, made.identity, first!.deviceId)
    await enroll(sam, made.identity, await newDevice())
  })

  it('once revoked, never unlock again', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const device = await newDevice()
    const made = await setUp(sam, device)
    const { nonce } = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    await revoke(sam, made.identity, device.deviceId)
    expect(
      await refusal(
        sam.as.mutation(api.devices.unlock, {
          deviceId: device.deviceId,
          nonce,
          signature: await signUnlock(sam, device, nonce),
          stepToken: await step(sam.who, 'unlock', deviceIdFields(device.deviceId)),
        }),
      ),
    ).toBe('deviceRevoked')
    expect(await refusal(sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId }))).toBe('deviceRevoked')
    const [row] = await sam.as.query(api.devices.list, {})
    expect(row?.revokedAt).toEqual(expect.any(Number))
    const stored = await t.run(async (ctx) => ctx.db.query('devices').first())
    expect(stored?.share).toBeUndefined()
    // Revoking needs the identity's SK too.
    const other = await newDevice()
    await enroll(sam, made.identity, other)
    expect(await refusal(revoke(sam, generateKeyPair(), other.deviceId))).toBe('signature')
  })
})

describe('nobody reaches another member’s keys or devices', () => {
  it('refuses another person on the same browser, and an owner or admin, on each of a member’s objects', async () => {
    const t = setup()
    const member = await signInCore(t, keys)
    const device = await newDevice()
    const made = await setUp(member, device)
    const owner = await signInCore(t, keys, person(), { role: 'owner' })
    const admin = await signInCore(t, keys, person(), { role: 'admin' })
    const other = await signInCore(t, keys)
    for (const intruder of [owner, admin, other]) {
      const theirs = await setUp(intruder, await newDevice())
      // The member's device: no challenge, no share (even with its K_sig), no revocation.
      expect(await refusal(intruder.as.mutation(api.devices.challenge, { deviceId: device.deviceId }))).toBe(
        'unknown device',
      )
      const mine = await intruder.as.mutation(api.keys.challenge, { op: 'enroll' })
      expect(
        await refusal(
          intruder.as.mutation(api.devices.unlock, {
            deviceId: device.deviceId,
            nonce: mine.nonce,
            signature: await signUnlock(intruder, device, mine.nonce),
            stepToken: await step(intruder.who, 'unlock', deviceIdFields(device.deviceId)),
          }),
        ),
      ).toBe('unknown device')
      expect(await refusal(revoke(intruder, theirs.identity, device.deviceId))).toBe('unknown device')
      // Their own lists and identity only.
      const list = await intruder.as.query(api.devices.list, {})
      expect(list.map((d) => d.deviceId)).not.toContain(device.deviceId)
      expect((await intruder.as.query(api.keys.identity, {})).publicKey).toBe(toBase64Url(theirs.identity.publicKey))
    }
    // The member's device and identity are untouched.
    expect((await unlock(member, device)).share).toBe(made.share)
    // And a challenge the member was given is nobody else's.
    const { nonce } = await member.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
    expect(
      await refusal(
        other.as.mutation(api.devices.unlock, {
          deviceId: device.deviceId,
          nonce,
          signature: await signUnlock(member, device, nonce),
          stepToken: await step(other.who, 'unlock', deviceIdFields(device.deviceId)),
        }),
      ),
    ).toBe('unknown device')
  })
})

describe('what the database holds', () => {
  it('has no identity key, signing key, recovery key, device copy or wrapping key', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const device = await newDevice()
    const made = await setUp(sam, device)
    const later = await signInCore(t, keys, sam.who)
    await unlock(later, device)
    const rk = decodeRecoveryKey(made.recoveryText)
    const signing = signingKeyPair(made.identity.privateKey)
    const secrets: [string, Uint8Array][] = [
      ['IK', made.identity.privateKey],
      ['SK', signing.privateKey],
      ['SK seed', signing.privateKey.subarray(0, 32)],
      ['RK', rk],
    ]
    const all = await dump(t)
    const b64 = (bytes: Uint8Array) => Buffer.from(bytes).toString('base64')
    for (const [name, bytes] of secrets) {
      for (const encoded of [toBase64Url(bytes), b64(bytes), Buffer.from(bytes).toString('hex')]) {
        expect(all.includes(encoded), name).toBe(false)
      }
    }
    expect(all.includes(made.recoveryText)).toBe(false)
    expect(all.includes(made.recoveryText.replaceAll('-', ''))).toBe(false)
    // The share is there (by design: alone it opens nothing), so the dump is a real one.
    expect(all.includes(made.share!)).toBe(true)
  })
})

describe('local mode', () => {
  it('has no trusted devices', async () => {
    localMode()
    const t = setup()
    const { signIn } = await import('./setup')
    const sam = await signIn(t, 'sam')
    expect(await refusal(sam.query(api.devices.list, {}))).toBe('notAvailable')
    expect(await refusal(sam.mutation(api.devices.challenge, { deviceId: 'x' }))).toBe('notAvailable')
  })
})
