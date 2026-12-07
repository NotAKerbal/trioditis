import { ConvexError, v } from 'convex/values'
import { components } from './_generated/api'
import type { Doc } from './_generated/dataModel'
import { internalMutation, mutation, query, type MutationCtx, type QueryCtx } from './_generated/server'
import { currentSession, requireSessionIfGiven } from './lib/session'
import { requireMember } from './lib/access'
import { takeToken } from './rateLimits'
import { audit } from './lib/audit'
import { decode, decodedLength, encode, isPublicKey, keyIdOf } from './lib/envelope'
import { sha256Hex } from './lib/hash'
import { sealBox } from './lib/seal'
import { identityMode, liveCaller, redeemStepToken } from './lib/coreIdentity'
import {
  backupFields,
  passwordFields,
  removePasskeyFields,
  resetFields,
  rotateFields,
  setupFields,
} from './lib/proofFields'
import {
  type ChallengeBinding,
  type Fields,
  identityVersion,
  isDeviceKey,
  isSigningKey,
  issueNonce,
  LEGACY_BYTES,
  legacyPlaintext,
  proofMessage,
  refuseProof,
  stepContext,
  takeNonce,
  verifyEd25519,
} from './lib/proof'

/**
 * The bridge key: clients seal outbound sends and login input to it. See
 * docs/architecture/bridge-protocol.md, Bridge key.
 */
export const bridge = query({
  args: {},
  returns: v.union(v.null(), v.object({ publicKey: v.string() })),
  handler: async (ctx) => {
    await requireMember(ctx)
    const publicKey = process.env.BRIDGE_PUBLIC_KEY
    return publicKey ? { publicKey } : null
  },
})

// Identity key setup and backups. The identity private key never reaches the server
// unwrapped: the client wraps it (packages/crypto `wrapIdentityKey`) with a key derived from
// the person's password, with their recovery key, and later with a passkey, and stores only
// those wraps. Setting up the key, and changing a backup, needs proof that the device holds
// the private key (a challenge only it can open): so the first key is one a device can really
// use, and a stolen session can't replace someone's backups and lock them out. A change also
// names the revision it replaces, so a stale device can't undo a newer one. See
// docs/architecture/client-api.md, Keys.

/**
 * The weakest password settings a backup may use: three passes over 64 MiB. Keep in step with
 * `MIN_PASSWORD_PARAMS` in packages/crypto (a test checks).
 */
export const MIN_OPSLIMIT = 3
export const MIN_MEMLIMIT = 64 * 1024 * 1024
const MAX_OPSLIMIT = 10
const MAX_MEMLIMIT = 1024 * 1024 * 1024
/** Passkey backups a person may have, so their backups always fit in one small read. */
export const MAX_PASSKEY_BACKUPS = 10
/** A passkey backup's PRF salt: 32 bytes, as WebAuthn's PRF extension takes them. */
const PRF_SALT_BYTES = 32
/** The longest credential ID kept, in base64url characters. */
const MAX_CREDENTIAL_ID_LENGTH = 512

const backupKind = v.union(v.literal('password'), v.literal('recovery'), v.literal('passkey'))
const passwordParams = v.object({
  alg: v.literal('argon2id13'),
  salt: v.string(),
  opslimit: v.number(),
  memlimit: v.number(),
})
const wrapped = v.object({ nonce: v.string(), ct: v.string() })

type Params = { salt: string; opslimit: number; memlimit: number }

/** A wrapped 32-byte X25519 private key: a 24-byte nonce, and 32 bytes plus a 16-byte tag. */
export function checkWrapped({ nonce, ct }: { nonce: string; ct: string }) {
  if (decodedLength(nonce) !== 24 || decodedLength(ct) !== 48) throw new ConvexError('That isn’t a wrapped key.')
}

/** At least the floor, never weaker than the backup it replaces, and at most what a browser can afford. */
function checkParams(params: Params, replacing?: Params) {
  const sane =
    decodedLength(params.salt) === 16 &&
    Number.isInteger(params.opslimit) &&
    Number.isInteger(params.memlimit) &&
    params.opslimit >= MIN_OPSLIMIT &&
    params.opslimit <= MAX_OPSLIMIT &&
    params.memlimit >= MIN_MEMLIMIT &&
    params.memlimit <= MAX_MEMLIMIT &&
    (!replacing || (params.opslimit >= replacing.opslimit && params.memlimit >= replacing.memlimit))
  if (!sane) throw new ConvexError('Those password settings aren’t allowed.')
}

export async function backupsOf(ctx: QueryCtx, userId: string) {
  return await ctx.db
    .query('keyBackups')
    .withIndex('by_user', (q) => q.eq('userId', userId))
    .take(50)
}

/**
 * `none`: no identity key yet. `needsBackup`: a key without every backup its mode needs. `ready`:
 * a password and a recovery backup in local mode; in core mode (ADR 0016 §3) a recovery backup
 * alone, since there is no Messages password: a page that keeps the identity in memory only is
 * a supported, ready state.
 */
export function keyState(member: Doc<'members'>, backups: Doc<'keyBackups'>[]) {
  if (!member.identityPublicKey) return 'none' as const
  const current = backups.filter((row) => row.kid === member.identityKid)
  const has = (kind: string) => current.some((row) => row.kind === kind)
  const needed = identityMode() === 'core' ? ['recovery'] : ['password', 'recovery']
  return needed.every(has) ? ('ready' as const) : ('needsBackup' as const)
}

// Proofs of possession (ADR 0016 §3; lib/proof.ts): an SK signature over a challenge from
// `keys.challenge`, the operation and its own arguments. The identity's decrypting key never
// runs on anything the server chose.

export const proofArg = v.object({ nonce: v.string(), signature: v.string() })
export type Proof = { nonce: string; signature: string }

/** What an SK challenge can be for. */
const SK_OPS: readonly string[] = ['setup', 'enroll', 'revoke', 'backup', 'password', 'rotate', 'reset']

/**
 * The sign-in a proof is made in, and so what its challenge is bound to: in core mode the
 * caller's live lease (its `sid`, version, generation and epoch), in local mode the Better
 * Auth session. Either way the caller must be `member`.
 */
export async function proofSigner(
  ctx: MutationCtx,
  member: Doc<'members'>,
  op: string,
  kind: ChallengeBinding['kind'],
  deviceId?: string,
): Promise<{ iss: string; binding: ChallengeBinding }> {
  const kv = identityVersion(member)
  if (identityMode() === 'core') {
    const caller = await liveCaller(ctx)
    if (!caller.ok) return refuseProof(`caller: ${caller.reason}`)
    const { lease } = caller
    if (lease.userId !== member.userId) return refuseProof('not the caller')
    return {
      iss: lease.issuer,
      binding: {
        userId: member.userId,
        kind,
        op,
        sid: lease.sid,
        leaseVersion: lease.version,
        gen: lease.gen,
        rep: lease.rep,
        kv,
        ...(deviceId === undefined ? {} : { deviceId }),
      },
    }
  }
  const session = await currentSession(ctx)
  if (!session || session.userId !== member.userId) return refuseProof('signed out')
  return { iss: 'local', binding: { userId: member.userId, kind, op, sid: session.sessionId, kv } }
}

/**
 * Checks an SK proof for `op` over the operation's `fields` and uses up its challenge, in the
 * mutation that does the operation (a refusal throws and rolls it all back). By the member's
 * signing key, or at setup by the one being registered.
 */
export async function checkProof(
  ctx: MutationCtx,
  member: Doc<'members'>,
  op: string,
  proof: Proof,
  fields: Fields,
  signingPublicKey = member.signingPublicKey,
) {
  const { iss, binding } = await proofSigner(ctx, member, op, 'sk')
  const nonce = await takeNonce(ctx, proof.nonce, binding)
  if (!signingPublicKey) {
    throw new ConvexError({
      code: 'signingKeyMissing',
      message: 'Unlock your key on this device once more to finish updating it, then try again.',
    })
  }
  const message = proofMessage({ iss, userId: member.userId, sid: binding.sid, op, kv: binding.kv }, nonce, fields)
  if (!verifyEd25519(proof.signature, message, signingPublicKey)) refuseProof('signature')
  return { iss, sid: binding.sid, kv: binding.kv, nonce }
}

/** The proof for a change to the person's existing key. */
async function checkKeyProof(ctx: MutationCtx, member: Doc<'members'>, op: string, proof: Proof, fields: Fields) {
  if (!member.identityPublicKey) throw new ConvexError('Set up this account’s key first.')
  await checkProof(ctx, member, op, proof, fields)
}

/** Refuses what core mode doesn't offer yet: it has no Messages password, and its passkeys are Core's. */
function localOnly() {
  if (identityMode() === 'core') throw new ConvexError({ code: 'notInCoreMode', message: 'Not available here.' })
}

/**
 * The next backup revision: above every revision the person's backups have had, including
 * removed ones, so a device holding an old revision can never match a newer backup.
 */
async function nextRevision(ctx: MutationCtx, member: Doc<'members'>, backups: Doc<'keyBackups'>[]) {
  const next = backups.reduce((n, row) => Math.max(n, row.revision), member.backupRevision ?? 0) + 1
  await ctx.db.patch(member._id, { backupRevision: next })
  return next
}

const backupRow = v.object({
  _id: v.id('keyBackups'),
  kid: v.string(),
  kind: backupKind,
  nonce: v.string(),
  ct: v.string(),
  params: v.optional(passwordParams),
  credentialId: v.optional(v.string()),
  prfSalt: v.optional(v.string()),
  revision: v.number(),
  createdAt: v.number(),
})

/**
 * The signed-in person's identity public key, its backups, and what to do: `none` (set the key
 * up on this device), `needsBackup` (add the missing backups from a device that has the key),
 * or `ready` (unlock on a new device with a backup).
 */
export const identity = query({
  args: {},
  returns: v.object({
    state: v.union(v.literal('none'), v.literal('needsBackup'), v.literal('ready')),
    publicKey: v.union(v.null(), v.string()),
    kid: v.union(v.null(), v.string()),
    signingPublicKey: v.union(v.null(), v.string()),
    kv: v.number(),
    backups: v.array(backupRow),
  }),
  handler: async (ctx) => {
    const member = await requireMember(ctx)
    const rows = await backupsOf(ctx, member.userId)
    return {
      state: keyState(member, rows),
      publicKey: member.identityPublicKey ?? null,
      kid: member.identityKid ?? null,
      signingPublicKey: member.signingPublicKey ?? null,
      kv: identityVersion(member),
      backups: rows.map(({ userId: _userId, _creationTime: _created, ...row }) => row),
    }
  },
})

/**
 * The signed-in person's older identities, each wrapped by the identity after it (slice 1c; ADR
 * 0016 §3, Revoking a device): newest first, from the one the current identity wraps back to the
 * first one kept, so a device holding the current identity opens each in turn (packages/crypto
 * `openHistory`) and reads what was sealed to them. Public keys and wraps only: no wrap opens
 * without the newer identity's private key. Empty before any rotation and after a reset.
 */
export const history = query({
  args: {},
  returns: v.array(
    v.object({
      kv: v.number(),
      by: v.number(),
      kid: v.string(),
      publicKey: v.string(),
      nonce: v.string(),
      ct: v.string(),
    }),
  ),
  handler: async (ctx) => {
    const member = await requireMember(ctx)
    const current = identityVersion(member)
    const rows = await ctx.db
      .query('identityHistory')
      .withIndex('by_user', (q) => q.eq('userId', member.userId).lt('kv', current))
      .order('desc')
      .collect()
    return rows.map(({ kv, by, kid, publicKey, nonce, ct }) => ({ kv, by, kid, publicKey, nonce, ct }))
  },
})

/**
 * A challenge for an SK proof (lib/proof.ts): 32 random bytes for `op`, valid two minutes,
 * used once, bound to this sign-in (in core mode the exact lease version, generation and
 * epoch) and the identity version. The device signs it with the identity's signing key, with
 * the operation's own arguments (packages/crypto `signProof`), and the operation takes it back.
 */
export const challenge = mutation({
  args: { op: v.string(), sessionId: v.optional(v.string()) },
  returns: v.object({ nonce: v.string(), expiresAt: v.number() }),
  handler: async (ctx, args) => {
    await requireSessionIfGiven(ctx, args.sessionId)
    const member = await requireMember(ctx)
    if (!SK_OPS.includes(args.op)) return refuseProof('op')
    const { binding } = await proofSigner(ctx, member, args.op, 'sk')
    return await issueNonce(ctx, binding)
  },
})

export const deviceArg = v.object({ deviceId: v.string(), sigPublicKey: v.string(), label: v.string() })
const DEVICE_ID = /^[A-Za-z0-9_-]{22}$/
/** Active devices a person may have (ADR 0016 §3). */
export const MAX_DEVICES = 20

/** A device's label as shown in the person's list: printable, short. */
function checkDevice(device: { deviceId: string; sigPublicKey: string; label: string }) {
  if (!DEVICE_ID.test(device.deviceId) || decodedLength(device.deviceId) !== 16) refuseProof('deviceId')
  if (!isDeviceKey(device.sigPublicKey)) refuseProof('sigPublicKey')
  let printable = true
  for (let i = 0; i < device.label.length; i++) {
    const code = device.label.charCodeAt(i)
    if (code < 0x20 || code === 0x7f) printable = false
  }
  if (device.label.length === 0 || device.label.length > 64 || !printable) refuseProof('label')
}

/**
 * Enrolls a device for `member` (ADR 0016 §3): a fresh 32-byte share, released later only to
 * the device's own `K_sig` signature. A retry with the same device and key gets the same share;
 * a device id that exists otherwise is refused. At most MAX_DEVICES active devices.
 */
export async function enrollDevice(
  ctx: MutationCtx,
  member: Doc<'members'>,
  device: { deviceId: string; sigPublicKey: string; label: string },
) {
  checkDevice(device)
  const existing = await ctx.db
    .query('devices')
    .withIndex('by_deviceId', (q) => q.eq('deviceId', device.deviceId))
    .unique()
  if (existing) {
    if (
      existing.userId === member.userId &&
      existing.sigPublicKey === device.sigPublicKey &&
      existing.share &&
      !existing.revokedAt &&
      existing.kv === identityVersion(member)
    ) {
      return existing.share
    }
    return refuseProof('device exists')
  }
  const active = (
    await ctx.db
      .query('devices')
      .withIndex('by_user', (q) => q.eq('userId', member.userId))
      .collect()
  ).filter((row) => !row.revokedAt)
  if (active.length >= MAX_DEVICES) {
    throw new ConvexError({ code: 'tooManyDevices', message: `Remove a device first: at most ${MAX_DEVICES}.` })
  }
  const share = encode(crypto.getRandomValues(new Uint8Array(32)))
  await ctx.db.insert('devices', {
    userId: member.userId,
    deviceId: device.deviceId,
    label: device.label,
    platform: 'web',
    sigPublicKey: device.sigPublicKey,
    share,
    kv: identityVersion(member),
    enrolledKv: identityVersion(member),
    createdAt: Date.now(),
  })
  await audit(ctx, { kind: 'user', id: member.userId }, 'device.enroll', device.deviceId)
  return share
}

/**
 * Sets up the identity: its public key, its signing key's public half (SK), and its backups, with
 * an SK proof (`keys.challenge({ op: 'setup' })`, signed over `setupFields`) by the signing key
 * being registered. Repeating it with the same key stores only what's missing; a different key
 * is refused (code `identityExists` in core mode).
 *
 * Local mode (Messages' own accounts): a password and a recovery backup, as before.
 *
 * Core mode (ADR 0016 §3): the recovery backup alone, no password; a `setup` step token for
 * exactly these arguments, from a Core sign-in in the last 10 minutes; and optionally this
 * device (`device`, "Trust this device"), enrolled in the same transaction, whose share it
 * returns. The recovery backup is committed whether or not a device comes with it.
 *
 * The server can't open the wraps, so it can't check they hold this key; the client checks
 * that before calling (packages/crypto `makeKeySetup`, `makeCoreKeySetup`).
 *
 * It answers which backups this call stored (`stored`), decided in the same transaction that
 * writes them. Two devices finishing setup at once: the first stores its key, and the other,
 * with a different key, is refused; with the same key, it learns from `stored` that nothing was
 * stored, without a second read that a change in between could fool.
 */
export const setup = mutation({
  args: {
    publicKey: v.string(),
    signingPublicKey: v.string(),
    password: v.optional(v.object({ nonce: v.string(), ct: v.string(), params: passwordParams })),
    recovery: wrapped,
    proof: proofArg,
    sessionId: v.optional(v.string()),
    stepToken: v.optional(v.string()),
    device: v.optional(deviceArg),
  },
  returns: v.object({
    kid: v.string(),
    kv: v.number(),
    stored: v.array(v.union(v.literal('password'), v.literal('recovery'))),
    share: v.union(v.null(), v.string()),
  }),
  handler: async (ctx, args) => {
    const core = identityMode() === 'core'
    await requireSessionIfGiven(ctx, args.sessionId)
    const fields = setupFields(args)
    if (core) {
      if (args.password) throw new ConvexError({ code: 'invalid', message: 'No password backup here.' })
      if (!args.stepToken) return refuseProof('step token')
      await redeemStepToken(ctx, args.stepToken, 'setup', stepContext('setup', fields))
    } else if (!args.password || args.device || args.stepToken) {
      throw new ConvexError('A password backup is required.')
    }
    const member = await requireMember(ctx)
    if (!isPublicKey(args.publicKey)) throw new ConvexError('That isn’t a valid public key.')
    if (!isSigningKey(args.signingPublicKey)) throw new ConvexError('That isn’t a valid signing key.')
    if (
      (member.identityPublicKey && member.identityPublicKey !== args.publicKey) ||
      (member.signingPublicKey && member.signingPublicKey !== args.signingPublicKey)
    ) {
      const message = 'This account already has an identity key. Unlock it with your password or recovery key.'
      throw new ConvexError(core ? { code: 'identityExists', message } : message)
    }
    // A key from before signing keys gets its SK only by the last legacy proof, which proves the
    // identity key itself (`keys.legacyChallenge`), never by naming one here.
    if (member.identityPublicKey && !member.signingPublicKey) {
      throw new ConvexError({
        code: 'signingKeyMissing',
        message: 'Unlock your key on this device once more to finish updating it, then try again.',
      })
    }
    if (args.password) {
      checkWrapped(args.password)
      checkParams(args.password.params)
    }
    checkWrapped(args.recovery)
    await checkProof(ctx, member, 'setup', args.proof, fields, args.signingPublicKey)
    const kid = keyIdOf(args.publicKey)
    const kv = identityVersion(member)
    const backups = await backupsOf(ctx, member.userId)
    const existing = backups.filter((row) => row.kid === kid)
    const kinds = core ? (['recovery'] as const) : (['password', 'recovery'] as const)
    const missing = kinds.filter((kind) => !existing.some((row) => row.kind === kind))
    if (!member.identityPublicKey || !member.signingPublicKey) {
      await ctx.db.patch(member._id, {
        identityPublicKey: args.publicKey,
        identityKid: kid,
        signingPublicKey: args.signingPublicKey,
        identityVersion: kv,
      })
    }
    if (missing.length > 0) {
      const revision = await nextRevision(ctx, member, backups)
      const now = Date.now()
      for (const kind of missing) {
        const wrap = kind === 'password' ? args.password! : args.recovery
        await ctx.db.insert('keyBackups', { userId: member.userId, kid, kind, ...wrap, revision, createdAt: now })
      }
      await audit(ctx, { kind: 'user', id: member.userId }, 'identity.setup', kid)
    }
    const share = args.device ? await enrollDevice(ctx, { ...member, identityVersion: kv }, args.device) : null
    return { kid, kv, stored: [...missing], share }
  },
})

/** Rotation and reset are core mode's (ADR 0016 §3; slice 1c). */
function coreOnly() {
  if (identityMode() !== 'core') throw new ConvexError({ code: 'notAvailable', message: 'Not available here.' })
}

/** The new identity's keys: valid, and not the current identity's. */
function checkNewIdentity(member: Doc<'members'>, publicKey: string, signingPublicKey: string) {
  if (!isPublicKey(publicKey)) throw new ConvexError('That isn’t a valid public key.')
  if (!isSigningKey(signingPublicKey)) throw new ConvexError('That isn’t a valid signing key.')
  if (publicKey === member.identityPublicKey || signingPublicKey === member.signingPublicKey) {
    refuseProof('not a new identity')
  }
}

/** Every backup row of the person, replaced by a new recovery wrap at the next revision. */
async function replaceAllBackups(
  ctx: MutationCtx,
  member: Doc<'members'>,
  kid: string,
  recovery: { nonce: string; ct: string },
) {
  const backups = await backupsOf(ctx, member.userId)
  const revision = await nextRevision(ctx, member, backups)
  for (const row of backups) await ctx.db.delete(row._id)
  await ctx.db.insert('keyBackups', {
    userId: member.userId,
    kid,
    kind: 'recovery',
    ...recovery,
    revision,
    createdAt: Date.now(),
  })
}

/**
 * Rotates the identity (ADR 0016 §3, Revoking a device; slice 1c), from any unlocked device: a new
 * IK and SK at version kv + 1, after a lost or suspect device was revoked, or a recovery key may
 * have leaked. It needs a `rotate` step token for exactly these arguments, an SK proof by the
 * current identity (`keys.challenge({ op: 'rotate' })`), and the same message signed at the new
 * version by the new SK (so the new key is one the device holds). In one transaction:
 *
 * - the identity becomes the new one; every backup of the old one goes (its recovery key and any
 *   passkey wrap open only the old identity), replaced by the new recovery key's wrap: a rotation
 *   always makes a new recovery key, since a device never holds the recovery key itself, and one
 *   that may have leaked must not open the new identity;
 * - `rotation`: the new identity under a key the old identity and `rotation.salt` give together
 *   (packages/crypto `rotationKey`). The salt is released only with an active device's share, so
 *   each remaining device takes the new identity at its next unlock; a revoked device can't;
 * - `history`: the old identity under a key the new one gives (`historyKey`), so messages sealed
 *   to it stay readable to the person, and to nobody who holds only the old identity.
 *
 * Devices keep their rows at the old version until they follow (`devices.unlock` and
 * `devices.advance`). The bridges' binding moves with the bridges themselves (phase 3).
 */
export const rotate = mutation({
  args: {
    publicKey: v.string(),
    signingPublicKey: v.string(),
    recovery: wrapped,
    rotation: v.object({ salt: v.string(), nonce: v.string(), ct: v.string() }),
    history: wrapped,
    proof: proofArg,
    newSignature: v.string(),
    stepToken: v.string(),
  },
  returns: v.object({ kid: v.string(), kv: v.number() }),
  handler: async (ctx, args) => {
    coreOnly()
    const member = await requireMember(ctx)
    const fromKv = identityVersion(member)
    const fields = rotateFields({ ...args, fromKv })
    const lease = await redeemStepToken(ctx, args.stepToken, 'rotate', stepContext('rotate', fields))
    if (member.userId !== lease.userId) return refuseProof('not the caller')
    if (!member.identityPublicKey || !member.identityKid || !member.signingPublicKey) {
      throw new ConvexError('Set up this account’s key first.')
    }
    checkNewIdentity(member, args.publicKey, args.signingPublicKey)
    checkWrapped(args.recovery)
    checkWrapped(args.rotation)
    checkWrapped(args.history)
    if (decodedLength(args.rotation.salt) !== 32) refuseProof('salt')
    const { iss, sid, nonce } = await checkProof(ctx, member, 'rotate', args.proof, fields)
    const toKv = fromKv + 1
    const message = proofMessage({ iss, userId: member.userId, sid, op: 'rotate', kv: toKv }, nonce, fields)
    if (!verifyEd25519(args.newSignature, message, args.signingPublicKey)) refuseProof('new signature')
    const kid = keyIdOf(args.publicKey)
    const now = Date.now()
    await ctx.db.insert('identityHistory', {
      userId: member.userId,
      kv: fromKv,
      kid: member.identityKid,
      publicKey: member.identityPublicKey,
      by: toKv,
      ...args.history,
      createdAt: now,
    })
    await ctx.db.insert('identityRotations', {
      userId: member.userId,
      from: fromKv,
      to: toKv,
      ...args.rotation,
      createdAt: now,
    })
    await replaceAllBackups(ctx, member, kid, args.recovery)
    await ctx.db.patch(member._id, {
      identityPublicKey: args.publicKey,
      identityKid: kid,
      signingPublicKey: args.signingPublicKey,
      identityVersion: toKv,
    })
    await audit(ctx, { kind: 'user', id: member.userId }, 'identity.rotate', kid)
    return { kid, kv: toKv }
  },
})

/**
 * Starts over with a new identity (ADR 0016 §3, Lost everything; slice 1c), for someone who has
 * no device, passkey or recovery key left to open theirs. It needs a `reset` step token, which
 * Core issues only after the person verified again in Core in the last 2 minutes (its `amr` and
 * `auth_time`), and an SK proof by the new key. Everything of the old identity goes: its backups,
 * rotations and history (sealed history is unreadable from now on), and every device is revoked.
 * This device may be enrolled at once (`device`), as at setup. The bridges move a person's binding
 * only by the operator's fenced replacement (phase 3), so a stolen session can't take over their
 * networks this way.
 */
export const reset = mutation({
  args: {
    publicKey: v.string(),
    signingPublicKey: v.string(),
    recovery: wrapped,
    proof: proofArg,
    stepToken: v.string(),
    device: v.optional(deviceArg),
  },
  returns: v.object({ kid: v.string(), kv: v.number(), share: v.union(v.null(), v.string()) }),
  handler: async (ctx, args) => {
    coreOnly()
    const member = await requireMember(ctx)
    const fromKv = identityVersion(member)
    const fields = resetFields({ ...args, fromKv })
    const lease = await redeemStepToken(ctx, args.stepToken, 'reset', stepContext('reset', fields))
    if (member.userId !== lease.userId) return refuseProof('not the caller')
    if (!member.identityPublicKey) throw new ConvexError({ code: 'noIdentity', message: 'Set up Messages instead.' })
    checkNewIdentity(member, args.publicKey, args.signingPublicKey)
    checkWrapped(args.recovery)
    await checkProof(ctx, member, 'reset', args.proof, fields, args.signingPublicKey)
    const toKv = fromKv + 1
    const kid = keyIdOf(args.publicKey)
    for (const table of ['identityRotations', 'identityHistory'] as const) {
      const rows = await ctx.db
        .query(table)
        .withIndex('by_user', (q) => q.eq('userId', member.userId))
        .collect()
      for (const row of rows) await ctx.db.delete(row._id)
    }
    const devices = await ctx.db
      .query('devices')
      .withIndex('by_user', (q) => q.eq('userId', member.userId))
      .collect()
    const now = Date.now()
    for (const device of devices) {
      if (device.share || !device.revokedAt)
        await ctx.db.patch(device._id, { share: undefined, revokedAt: device.revokedAt ?? now })
    }
    await replaceAllBackups(ctx, member, kid, args.recovery)
    await ctx.db.patch(member._id, {
      identityPublicKey: args.publicKey,
      identityKid: kid,
      signingPublicKey: args.signingPublicKey,
      identityVersion: toKv,
    })
    await audit(ctx, { kind: 'user', id: member.userId }, 'identity.reset', kid)
    const share = args.device ? await enrollDevice(ctx, { ...member, identityVersion: toKv }, args.device) : null
    return { kid, kv: toKv, share }
  },
})

/** Checks a replacement for the backup of `kind` (and `credentialId`) against what's stored. */
export async function checkReplacement(
  ctx: MutationCtx,
  member: Doc<'members'>,
  args: { kind: Doc<'keyBackups'>['kind']; expectedRevision: number; params?: Params; credentialId?: string },
) {
  if (!member.identityKid) throw new ConvexError('Set up this account’s key first.')
  const backups = await backupsOf(ctx, member.userId)
  const current = backups.filter(
    (row) => row.kind === args.kind && (args.kind !== 'passkey' || row.credentialId === args.credentialId),
  )
  const revision = current.reduce((n, row) => Math.max(n, row.revision), 0)
  if (revision !== args.expectedRevision) {
    throw new ConvexError('This backup changed on another device. Reload and try again.')
  }
  if (args.kind === 'password') {
    if (!args.params) throw new ConvexError('A password backup needs its password settings.')
    checkParams(args.params, current[0]?.params)
  }
  if (args.kind === 'passkey' && current.length === 0) {
    const passkeys = backups.filter((row) => row.kind === 'passkey').length
    if (passkeys >= MAX_PASSKEY_BACKUPS) {
      throw new ConvexError(`You can have at most ${MAX_PASSKEY_BACKUPS} passkey backups. Remove one first.`)
    }
  }
  return { current, backups, kid: member.identityKid }
}

/** Replaces `current` with the new wrap, at the next revision, which it returns. */
export async function replaceBackup(
  ctx: MutationCtx,
  member: Doc<'members'>,
  { current, backups, kid }: { current: Doc<'keyBackups'>[]; backups: Doc<'keyBackups'>[]; kid: string },
  wrap: Omit<Doc<'keyBackups'>, '_id' | '_creationTime' | 'userId' | 'kid' | 'revision' | 'createdAt'>,
) {
  const revision = await nextRevision(ctx, member, backups)
  for (const row of current) await ctx.db.delete(row._id)
  await ctx.db.insert('keyBackups', { userId: member.userId, kid, ...wrap, revision, createdAt: Date.now() })
  await audit(ctx, { kind: 'user', id: member.userId }, `identity.backup.${wrap.kind}`, kid)
  return revision
}

/**
 * Replaces the backup of one kind: a new recovery key, or a passkey (one per `credentialId`,
 * at most ten, each with a 32-byte PRF salt). It must wrap the current identity key, come with
 * `proof` from `keys.challenge`, and name the `expectedRevision` it replaces (0 for a new
 * one). A password change goes through `account.changePassword` instead, so the sign-in
 * password changes with it.
 */
export const putBackup = mutation({
  args: {
    kind: v.union(v.literal('recovery'), v.literal('passkey')),
    nonce: v.string(),
    ct: v.string(),
    credentialId: v.optional(v.string()),
    prfSalt: v.optional(v.string()),
    proof: proofArg,
    expectedRevision: v.number(),
    sessionId: v.optional(v.string()),
  },
  returns: v.object({ revision: v.number() }),
  handler: async (ctx, args) => {
    localOnly()
    await requireSessionIfGiven(ctx, args.sessionId)
    const member = await requireMember(ctx)
    checkWrapped(args)
    if (
      args.kind === 'passkey' &&
      !(
        args.credentialId &&
        args.credentialId.length <= MAX_CREDENTIAL_ID_LENGTH &&
        decodedLength(args.credentialId) &&
        args.prfSalt &&
        decodedLength(args.prfSalt) === PRF_SALT_BYTES
      )
    ) {
      throw new ConvexError('A passkey backup needs its credential and a 32-byte PRF salt.')
    }
    // Only for a passkey on this account, checked in this transaction: so a backup is never made
    // for someone else's credential, nor lands after its passkey was removed.
    if (args.kind === 'passkey' && !(await passkeyOf(ctx, member.userId, args.credentialId!))) {
      throw new ConvexError('That passkey isn’t on your account any more. Add it again, then try again.')
    }
    const replacing = await checkReplacement(ctx, member, args)
    await checkKeyProof(ctx, member, 'backup', args.proof, backupFields(args))
    const revision = await replaceBackup(ctx, member, replacing, {
      kind: args.kind,
      nonce: args.nonce,
      ct: args.ct,
      ...(args.kind === 'passkey' ? { credentialId: args.credentialId, prfSalt: args.prfSalt } : {}),
    })
    return { revision }
  },
})

/** The person's Better Auth passkey with `credentialId`, if they have it. */
async function passkeyOf(ctx: QueryCtx, userId: string, credentialId: string) {
  const row = (await ctx.runQuery(components.betterAuth.adapter.findOne, {
    model: 'passkey',
    where: [{ field: 'credentialID', value: credentialId }],
  })) as { _id: string; userId: string } | null
  return row?.userId === userId ? row : null
}

/** Removes the person's passkey backups for `credentialId`, keeping the revision counter up. */
async function removeBackupsOf(ctx: MutationCtx, member: Doc<'members'>, credentialId: string) {
  // Before a backup goes, the counter holds at least its revision, even for an account
  // whose backups were written before the counter existed.
  const seen = (await backupsOf(ctx, member.userId)).reduce((n, row) => Math.max(n, row.revision), 0)
  if ((member.backupRevision ?? 0) < seen) await ctx.db.patch(member._id, { backupRevision: seen })
  const rows = await ctx.db
    .query('keyBackups')
    .withIndex('by_user', (q) => q.eq('userId', member.userId).eq('kind', 'passkey'))
    .take(50)
  for (const row of rows) if (row.credentialId === credentialId) await ctx.db.delete(row._id)
}

/**
 * Removes a passkey backup, with `proof`. Password and recovery backups are replaced, never
 * removed. A backup made again for the same credential gets a new revision, never its old one.
 */
export const removePasskeyBackup = mutation({
  args: { credentialId: v.string(), proof: proofArg, sessionId: v.optional(v.string()) },
  returns: v.null(),
  handler: async (ctx, { credentialId, proof, sessionId }) => {
    localOnly()
    await requireSessionIfGiven(ctx, sessionId)
    const member = await requireMember(ctx)
    await checkKeyProof(ctx, member, 'backup', proof, removePasskeyFields('removePasskeyBackup', credentialId))
    await removeBackupsOf(ctx, member, credentialId)
    return null
  },
})

/**
 * The signed-in person's passkeys, as Better Auth has them, for listing in settings. Read here
 * rather than from Better Auth's own route so it answers for the page's session (`sessionId`)
 * and never for whoever another tab signed in as.
 */
export const passkeys = query({
  args: { sessionId: v.optional(v.string()) },
  returns: v.array(
    v.object({
      credentialId: v.string(),
      name: v.union(v.null(), v.string()),
      createdAt: v.union(v.null(), v.number()),
      backedUp: v.boolean(),
    }),
  ),
  handler: async (ctx, { sessionId }) => {
    await requireSessionIfGiven(ctx, sessionId)
    const member = await requireMember(ctx)
    const { page } = (await ctx.runQuery(components.betterAuth.adapter.findMany, {
      model: 'passkey',
      where: [{ field: 'userId', value: member.userId }],
      paginationOpts: { cursor: null, numItems: 100 },
    })) as { page: { credentialID: string; name?: string | null; createdAt?: number | null; backedUp: boolean }[] }
    return page.map((row) => ({
      credentialId: row.credentialID,
      name: row.name ?? null,
      createdAt: row.createdAt ?? null,
      backedUp: row.backedUp,
    }))
  },
})

/**
 * Removes a passkey: its backups and its sign-in credential, in this one transaction, so no
 * half-removed passkey is left that the person thinks is gone but still opens their key. Needs
 * `proof`, like any backup change. A credential that's no longer registered just loses its backups.
 */
export const removePasskey = mutation({
  args: { credentialId: v.string(), proof: proofArg, sessionId: v.optional(v.string()) },
  returns: v.null(),
  handler: async (ctx, { credentialId, proof, sessionId }) => {
    localOnly()
    await requireSessionIfGiven(ctx, sessionId)
    const member = await requireMember(ctx)
    await checkKeyProof(ctx, member, 'backup', proof, removePasskeyFields('removePasskey', credentialId))
    await removeBackupsOf(ctx, member, credentialId)
    const passkey = await passkeyOf(ctx, member.userId, credentialId)
    if (passkey) {
      await ctx.runMutation(components.betterAuth.adapter.deleteOne, {
        input: { model: 'passkey', where: [{ field: '_id', value: passkey._id }] },
      })
    }
    await audit(ctx, { kind: 'user', id: member.userId }, 'passkey.remove', member.identityKid)
    return null
  },
})

/** Current-password checks per account: as many as a person retyping would need. */
const PASSWORD_CHECK_LIMIT = { window: 60, max: 5 }

const passwordWrap = {
  nonce: v.string(),
  ct: v.string(),
  params: passwordParams,
  expectedRevision: v.number(),
  // `account.changePassword`'s `sessionId`, checked again here in the transaction that
  // writes, since the session can end between the action's own check and this.
  sessionId: v.optional(v.string()),
}

/**
 * `account.changePassword`, before anything else: the proof (used up here), the revision and
 * the settings. Checked first so a session without the key can't use the action to test
 * passwords; the revision is checked again when the change commits.
 */
export const checkPasswordChange = internalMutation({
  args: { userId: v.string(), proof: proofArg, ...passwordWrap },
  returns: v.null(),
  handler: async (ctx, args) => {
    localOnly()
    await requireSessionIfGiven(ctx, args.sessionId, args.userId)
    const member = await memberById(ctx, args.userId)
    checkWrapped(args)
    await checkReplacement(ctx, member, {
      kind: 'password',
      expectedRevision: args.expectedRevision,
      params: args.params,
    })
    await checkKeyProof(ctx, member, 'password', args.proof, passwordFields(args))
    // The action checks the current password next, and a session that holds the key could
    // otherwise test guesses as fast as it can get proofs. Counted per account, like sign-in,
    // and here, so a session that has ended (checked above) spends nothing.
    const limit = await takeToken(ctx, {
      key: await sha256Hex(`password-check|${args.userId}`),
      ...PASSWORD_CHECK_LIMIT,
    })
    if (!limit.allowed) {
      throw new ConvexError(
        `Too many password attempts. Try again in ${limit.retryAfter ?? PASSWORD_CHECK_LIMIT.window} seconds.`,
      )
    }
    return null
  },
})

/** The person's email-and-password sign-in credential in Better Auth, if they have one. */
export async function credentialOf(ctx: QueryCtx, userId: string) {
  const account = (await ctx.runQuery(components.betterAuth.adapter.findOne, {
    model: 'account',
    where: [
      { field: 'userId', value: userId },
      { field: 'providerId', value: 'credential' },
    ],
  })) as { _id: string; password?: string | null } | null
  return account?.password ? { accountId: account._id, passwordHash: account.password } : null
}

/**
 * `account.changePassword`'s one write: the sign-in credential and the password backup change
 * together in this transaction, or neither does. It commits only if neither changed since the
 * action read them: the backup is still at `expectedRevision`, and the credential still holds
 * `previousHash`, the hash the current password was checked against. Of two changes racing,
 * one commits and the other is refused with nothing changed.
 */
export const commitPasswordChange = internalMutation({
  args: { userId: v.string(), previousHash: v.string(), newHash: v.string(), ...passwordWrap },
  returns: v.object({ revision: v.number() }),
  handler: async (ctx, args) => {
    localOnly()
    await requireSessionIfGiven(ctx, args.sessionId, args.userId)
    const member = await memberById(ctx, args.userId)
    checkWrapped(args)
    const replacing = await checkReplacement(ctx, member, {
      kind: 'password',
      expectedRevision: args.expectedRevision,
      params: args.params,
    })
    const credential = await credentialOf(ctx, member.userId)
    if (!credential || credential.passwordHash !== args.previousHash) {
      throw new ConvexError('Your password changed on another device. Reload and try again.')
    }
    await ctx.runMutation(components.betterAuth.adapter.updateOne, {
      input: {
        model: 'account',
        where: [{ field: '_id', value: credential.accountId }],
        update: { password: args.newHash, updatedAt: Date.now() },
      },
    })
    // A sign-in with the old password still under way ends its session as it starts (auth.ts).
    await ctx.db.patch(member._id, { credentialVersion: (member.credentialVersion ?? 0) + 1 })
    const revision = await replaceBackup(ctx, member, replacing, {
      kind: 'password',
      nonce: args.nonce,
      ct: args.ct,
      params: args.params,
    })
    return { revision }
  },
})

export async function memberById(ctx: QueryCtx, userId: string) {
  const member = await ctx.db
    .query('members')
    .withIndex('by_userId', (q) => q.eq('userId', userId))
    .unique()
  if (!member) throw new ConvexError('Your account isn’t a member of this server.')
  return member
}

// The last legacy proof (ADR 0016 §3): a member set up before signing keys adds SK at their next
// unlock. The server seals a plaintext of an exact form (lib/proof.ts' `legacyPlaintext`: a
// label, the person, the hash of the signing key being added, a nonce) to the identity key; the
// device opens it, returns it only if it has exactly that form (packages/crypto
// `openLegacyProof`; no content key does), and signs it with the new signing key. Local mode
// only: every Core member has SK from setup.

const LEGACY_TTL_MS = 2 * 60 * 1000

/** The sealed legacy challenge for adding `signingPublicKey`. */
export const legacyChallenge = mutation({
  args: { signingPublicKey: v.string(), sessionId: v.optional(v.string()) },
  returns: v.object({ sealed: v.string(), expiresAt: v.number() }),
  handler: async (ctx, args) => {
    localOnly()
    await requireSessionIfGiven(ctx, args.sessionId)
    return await issueLegacyChallenge(ctx, await requireMember(ctx), args.signingPublicKey)
  },
})

/**
 * Adds the signing key with the opened legacy challenge (`plaintext`) and its SK `signature`, in
 * one transaction that also uses the challenge up. The plaintext must be exactly the one sealed
 * for this person, this identity key and this signing key; a key that's already there is a
 * no-op. Announced like an enrollment (the audit row; the person's devices list in later slices).
 */
export const addSigningKey = mutation({
  args: {
    signingPublicKey: v.string(),
    plaintext: v.string(),
    signature: v.string(),
    sessionId: v.optional(v.string()),
  },
  returns: v.null(),
  handler: async (ctx, { sessionId, ...legacy }) => {
    localOnly()
    await requireSessionIfGiven(ctx, sessionId)
    const member = await requireMember(ctx)
    if (member.signingPublicKey === legacy.signingPublicKey) return null
    await commitLegacyProof(ctx, member, legacy)
    return null
  },
})

export const legacyArg = v.object({ signingPublicKey: v.string(), plaintext: v.string(), signature: v.string() })

/**
 * Checks a legacy proof and commits its signing key, using its challenge up, in the caller's
 * transaction: the plaintext must be exactly the one sealed for this person, this identity key
 * and this signing key, unexpired, and signed by that signing key.
 */
export async function commitLegacyProof(
  ctx: MutationCtx,
  member: Doc<'members'>,
  legacy: { signingPublicKey: string; plaintext: string; signature: string },
) {
  if (member.signingPublicKey) throw new ConvexError({ code: 'signingKeyExists', message: 'Nothing to update.' })
  if (!member.identityPublicKey || decodedLength(legacy.plaintext) !== LEGACY_BYTES) return refuseProof('legacy proof')
  if (!isSigningKey(legacy.signingPublicKey)) return refuseProof('legacy proof')
  const plaintext = decode(legacy.plaintext)
  const expected = legacyPlaintext(member.userId, legacy.signingPublicKey, plaintext.subarray(89))
  if (encode(expected) !== legacy.plaintext) return refuseProof('legacy proof')
  const hash = await sha256Hex(legacy.plaintext)
  const rows = await ctx.db
    .query('keyChallenges')
    .withIndex('by_user', (q) => q.eq('userId', member.userId))
    .take(20)
  const now = Date.now()
  const match = rows.find(
    (row) =>
      row.hash === hash &&
      row.publicKey === member.identityPublicKey &&
      row.signingPublicKey === legacy.signingPublicKey &&
      row.expiresAt > now,
  )
  if (!match) return refuseProof('legacy challenge used or expired')
  if (!verifyEd25519(legacy.signature, plaintext, legacy.signingPublicKey)) return refuseProof('signature')
  for (const row of rows) if (row === match || row.expiresAt <= now) await ctx.db.delete(row._id)
  await ctx.db.patch(member._id, {
    signingPublicKey: legacy.signingPublicKey,
    identityVersion: identityVersion(member),
  })
  await audit(ctx, { kind: 'user', id: member.userId }, 'identity.signingKey', member.identityKid)
}

/** Seals a legacy challenge for `member` adding `signingPublicKey`, and records it. */
export async function issueLegacyChallenge(ctx: MutationCtx, member: Doc<'members'>, signingPublicKey: string) {
  if (!member.identityPublicKey) throw new ConvexError('Set up this account’s key first.')
  if (member.signingPublicKey) throw new ConvexError({ code: 'signingKeyExists', message: 'Nothing to update.' })
  if (!isSigningKey(signingPublicKey)) throw new ConvexError('That isn’t a valid signing key.')
  const nonce = crypto.getRandomValues(new Uint8Array(32))
  const plaintext = legacyPlaintext(member.userId, signingPublicKey, nonce)
  const old = await ctx.db
    .query('keyChallenges')
    .withIndex('by_user', (q) => q.eq('userId', member.userId))
    .take(20)
  for (const row of old.slice(0, Math.max(0, old.length - 4))) await ctx.db.delete(row._id)
  const expiresAt = Date.now() + LEGACY_TTL_MS
  await ctx.db.insert('keyChallenges', {
    userId: member.userId,
    hash: await sha256Hex(encode(plaintext)),
    publicKey: member.identityPublicKey,
    signingPublicKey,
    expiresAt,
  })
  return { sealed: encode(sealBox(plaintext, decode(member.identityPublicKey))), expiresAt }
}
