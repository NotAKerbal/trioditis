import { ConvexError, v } from 'convex/values'
import { mutation, query } from './_generated/server'
import { requireMember } from './lib/access'
import { audit } from './lib/audit'
import { identityMode, redeemStepToken } from './lib/coreIdentity'
import {
  identityVersion,
  issueNonce,
  refuseProof,
  stepContext,
  takeNonce,
  unlockMessage,
  verifyP256,
} from './lib/proof'
import { checkProof, enrollDevice, proofArg, proofSigner } from './keys'
import { deviceIdFields, enrollFields } from './lib/proofFields'
import type { Doc } from './_generated/dataModel'
import type { MutationCtx } from './_generated/server'

// Trusted devices (ADR 0016 of the v2 repository, §3), core mode. A device keeps its copy of the
// identity, `C`, under its own non-extractable `K_dev` and a key derived from its share `S`; the
// server keeps only `S` and the device's public `K_sig`, and releases `S` only to a `K_sig`
// signature over a fresh challenge, from the device's own person's live lease, with an `unlock`
// step token. `S` without `C` opens nothing, and `C` without `S` neither. Every function acts on
// the caller's own devices only: there is no way to name another member's, whatever the role.

/** The caller's own device with `deviceId`, active: else refused, saying nothing of anyone else's. */
async function ownDevice(ctx: MutationCtx, member: Doc<'members'>, deviceId: string) {
  const device = await ctx.db
    .query('devices')
    .withIndex('by_deviceId', (q) => q.eq('deviceId', deviceId))
    .unique()
  if (!device || device.userId !== member.userId) return refuseProof('unknown device')
  return device
}

/** Trusted devices are core mode's (ADR 0016 §3); Messages' own accounts unlock as before. */
function coreOnly() {
  if (identityMode() !== 'core') throw new ConvexError({ code: 'notAvailable', message: 'Not available here.' })
}

const revoked = () => {
  throw new ConvexError({ code: 'deviceRevoked', message: 'This device was removed. Unlock with your recovery key.' })
}

/**
 * A challenge for this device's unlock: 32 random bytes, two minutes, single use, bound to the
 * caller's exact lease (`sid` and version), its generation and epoch, the device and the
 * identity version.
 */
export const challenge = mutation({
  args: { deviceId: v.string(), op: v.optional(v.union(v.literal('unlock'), v.literal('advance'))) },
  returns: v.object({ nonce: v.string(), expiresAt: v.number() }),
  handler: async (ctx, { deviceId, op = 'unlock' }) => {
    coreOnly()
    const member = await requireMember(ctx)
    const device = await ownDevice(ctx, member, deviceId)
    if (device.revokedAt || !device.share) return revoked()
    const { binding } = await proofSigner(ctx, member, op, 'device', deviceId)
    return await issueNonce(ctx, binding)
  },
})

const rotationRow = v.object({ from: v.number(), to: v.number(), salt: v.string(), nonce: v.string(), ct: v.string() })

/**
 * The rotations from version `from` to `to`, in order, each the next's start (slice 1c), or null
 * when one is missing (a reset removed them): such a device recovers by the recovery key.
 */
async function rotationsBetween(ctx: MutationCtx, userId: string, from: number, to: number) {
  const out: { from: number; to: number; salt: string; nonce: string; ct: string }[] = []
  for (let kv = from; kv < to; kv++) {
    const row = await ctx.db
      .query('identityRotations')
      .withIndex('by_user', (q) => q.eq('userId', userId).eq('from', kv))
      .unique()
    if (!row || row.to !== kv + 1) return null
    out.push({ from: row.from, to: row.to, salt: row.salt, nonce: row.nonce, ct: row.ct })
  }
  return out
}

/**
 * Releases the device's share `S` to its own `K_sig` signature over `unlockMessage` (the
 * deployment, person, sign-in, device, identity version, operation, the challenge and the PIN
 * proof's hash, or `none`), with an `unlock` step token for this device. In one transaction:
 * the step token is redeemed, the challenge taken back, the signature checked, then `S` read,
 * so concurrent retries with one challenge get one answer. A revoked device, another member's,
 * or one of an older identity version gets nothing.
 */
export const unlock = mutation({
  args: {
    deviceId: v.string(),
    nonce: v.string(),
    signature: v.string(),
    stepToken: v.string(),
    /** The version of the device's own copy (its `C`); the device's row's when left out. */
    kv: v.optional(v.number()),
  },
  returns: v.object({ share: v.string(), kv: v.number(), rotations: v.array(rotationRow) }),
  handler: async (ctx, args) => {
    coreOnly()
    const lease = await redeemStepToken(
      ctx,
      args.stepToken,
      'unlock',
      stepContext('unlock', deviceIdFields(args.deviceId)),
    )
    const member = await requireMember(ctx)
    if (member.userId !== lease.userId) return refuseProof('not the caller')
    const device = await ownDevice(ctx, member, args.deviceId)
    if (device.revokedAt || !device.share) return revoked()
    const current = identityVersion(member)
    // The copy's version: from the one it was enrolled at to the row's (a device whose new copy
    // after a rotation wasn't kept yet names the one before).
    const kv = args.kv ?? device.kv
    if (!Number.isSafeInteger(kv) || kv < (device.enrolledKv ?? device.kv) || kv > device.kv) return revoked()
    const rotations = await rotationsBetween(ctx, member.userId, kv, current)
    if (!rotations) return revoked()
    const { iss, binding } = await proofSigner(ctx, member, 'unlock', 'device', args.deviceId)
    const nonce = await takeNonce(ctx, args.nonce, binding)
    const message = unlockMessage(
      { iss, userId: member.userId, sid: binding.sid, deviceId: args.deviceId, kv, op: 'unlock' },
      nonce,
    )
    if (!verifyP256(args.signature, message, device.sigPublicKey)) return refuseProof('signature')
    await ctx.db.patch(device._id, { lastUnlockAt: Date.now() })
    return { share: device.share, kv, rotations }
  },
})

/**
 * Moves this device's row to the current identity version once it followed the rotations its
 * unlock gave it (slice 1c): a `K_sig` signature over the unlock message for `advance` at the
 * current version, with a fresh `devices.challenge({ op: 'advance' })`. The device keeps its new
 * copy only after this answers, and an unlock may still name the version before.
 */
export const advance = mutation({
  args: { deviceId: v.string(), nonce: v.string(), signature: v.string() },
  returns: v.object({ kv: v.number() }),
  handler: async (ctx, args) => {
    coreOnly()
    const member = await requireMember(ctx)
    const device = await ownDevice(ctx, member, args.deviceId)
    if (device.revokedAt || !device.share) return revoked()
    const kv = identityVersion(member)
    const { iss, binding } = await proofSigner(ctx, member, 'advance', 'device', args.deviceId)
    const nonce = await takeNonce(ctx, args.nonce, binding)
    const message = unlockMessage(
      { iss, userId: member.userId, sid: binding.sid, deviceId: args.deviceId, kv, op: 'advance' },
      nonce,
    )
    if (!verifyP256(args.signature, message, device.sigPublicKey)) return refuseProof('signature')
    if (device.kv < kv) await ctx.db.patch(device._id, { kv, enrolledKv: device.enrolledKv ?? device.kv })
    return { kv }
  },
})

/**
 * Enrolls this device for the caller's identity, after it unlocked by another way (the recovery
 * key on a clean browser): an SK proof over the device's id, `K_sig` and label, and an `enroll`
 * step token for exactly those. Returns its share.
 */
export const enroll = mutation({
  args: { deviceId: v.string(), sigPublicKey: v.string(), label: v.string(), proof: proofArg, stepToken: v.string() },
  returns: v.object({ share: v.string(), kv: v.number() }),
  handler: async (ctx, { proof, stepToken, ...device }) => {
    coreOnly()
    const fields = enrollFields(device)
    const lease = await redeemStepToken(ctx, stepToken, 'enroll', stepContext('enroll', fields))
    const member = await requireMember(ctx)
    if (member.userId !== lease.userId) return refuseProof('not the caller')
    if (!member.identityPublicKey || !member.signingPublicKey) throw new ConvexError('Set up this account’s key first.')
    await checkProof(ctx, member, 'enroll', proof, fields)
    return { share: await enrollDevice(ctx, member, device), kv: identityVersion(member) }
  },
})

/** The caller's devices, newest first, with no share or key: for the person's own list. */
export const list = query({
  args: {},
  returns: v.array(
    v.object({
      deviceId: v.string(),
      label: v.string(),
      platform: v.literal('web'),
      createdAt: v.number(),
      lastUnlockAt: v.union(v.null(), v.number()),
      revokedAt: v.union(v.null(), v.number()),
    }),
  ),
  handler: async (ctx) => {
    coreOnly()
    const member = await requireMember(ctx)
    const rows = await ctx.db
      .query('devices')
      .withIndex('by_user', (q) => q.eq('userId', member.userId))
      .order('desc')
      .take(100)
    return rows.map((row) => ({
      deviceId: row.deviceId,
      label: row.label,
      platform: row.platform,
      createdAt: row.createdAt,
      lastUnlockAt: row.lastUnlockAt ?? null,
      revokedAt: row.revokedAt ?? null,
    }))
  },
})

/**
 * Revokes one of the caller's devices (from any unlocked device, this one included: "Forget this
 * device"): its share is deleted and its `K_sig` refused from then on. An SK proof over the
 * device's id and a `revoke` step token for it. It prevents future releases only; a device that
 * already unlocked may have kept the identity (rotation, slice 1c).
 */
export const revoke = mutation({
  args: { deviceId: v.string(), proof: proofArg, stepToken: v.string() },
  returns: v.null(),
  handler: async (ctx, { deviceId, proof, stepToken }) => {
    coreOnly()
    const lease = await redeemStepToken(ctx, stepToken, 'revoke', stepContext('revoke', deviceIdFields(deviceId)))
    const member = await requireMember(ctx)
    if (member.userId !== lease.userId) return refuseProof('not the caller')
    await checkProof(ctx, member, 'revoke', proof, deviceIdFields(deviceId))
    const device = await ownDevice(ctx, member, deviceId)
    if (device.revokedAt) return null
    await ctx.db.patch(device._id, { share: undefined, revokedAt: Date.now() })
    await audit(ctx, { kind: 'user', id: member.userId }, 'device.revoke', deviceId)
    return null
  },
})
