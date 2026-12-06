import { ConvexError, v } from 'convex/values'
import { internalMutation, internalQuery } from './_generated/server'
import type { MutationCtx } from './_generated/server'
import { audit } from './lib/audit'
import { currentRep, identityMode } from './lib/coreIdentity'
import { decode, encode } from './lib/envelope'
import { sha256 } from '@noble/hashes/sha2.js'

// After a restore, in core mode (ADR 0016 of the v2 repository, §3, "Backups and restore",
// step 5): trust is reset. project.sh calls these with the deployment's admin key, once the new
// restore epoch is in Messages' settings and every verifier has acknowledged it, and before Core
// reopens: every lease and its tokens, every redeemed step token's row, every challenge and every
// sign-in browser ticket are discarded, and every device's share is invalidated, so every device
// recovers by the recovery key (or, from phase 5, a passkey or QR). Passkey wraps are deleted only
// for credentials a complete snapshot from Core says the person no longer has.

const PHASES = [
  'leases',
  'leaseTokens',
  'stepTokens',
  'challenges',
  'keyChallenges',
  'tickets',
  'devices',
  'wraps',
] as const
type Phase = (typeof PHASES)[number]
const phase = v.union(...PHASES.map((p) => v.literal(p)))
/** Rows one call handles, so a call stays well within a transaction's limits. */
const BATCH = 100

const snapshot = v.object({
  format: v.literal(1),
  takenAt: v.number(),
  complete: v.boolean(),
  people: v.array(v.object({ sub: v.string(), cred: v.array(v.string()) })),
})

/** A credential id as Core's tokens and snapshots name it: SHA-256, first 16 bytes, base64url. */
export function credentialHash(credentialId: string) {
  return encode(sha256(decode(credentialId)).subarray(0, 16))
}

async function deleteSome(
  ctx: MutationCtx,
  table: 'coreLeases' | 'coreLeaseTokens' | 'stepTokens' | 'proofChallenges' | 'keyChallenges' | 'signinTickets',
) {
  const rows = await ctx.db.query(table).take(BATCH)
  for (const row of rows) await ctx.db.delete(row._id)
  return rows.length === BATCH
}

/**
 * One batch of step 5 for the epoch `rep`, which must be the deployment's current one (so it
 * never runs before the epoch moved, nor for another restore). Returns the phase and cursor to
 * call it with next, or `phase: null` once done. Safe to run again: each phase only removes or
 * invalidates, and a wrap is kept whenever the snapshot is incomplete.
 */
export const afterRestore = internalMutation({
  args: {
    rep: v.number(),
    snapshot,
    phase: v.optional(phase),
    cursor: v.optional(v.union(v.string(), v.null())),
  },
  returns: v.object({
    phase: v.union(phase, v.null()),
    cursor: v.union(v.string(), v.null()),
    deleted: v.number(),
  }),
  handler: async (ctx, args) => {
    if (identityMode() !== 'core') throw new ConvexError({ code: 'notAvailable' })
    if (args.rep !== currentRep()) throw new ConvexError({ code: 'epoch', message: 'Not the current restore epoch.' })
    const current: Phase = args.phase ?? 'leases'
    const cursor = args.cursor ?? null
    const next = (more: boolean, nextCursor: string | null, deleted: number) =>
      more
        ? { phase: current, cursor: nextCursor, deleted }
        : { phase: PHASES[PHASES.indexOf(current) + 1] ?? null, cursor: null, deleted }
    switch (current) {
      case 'leases':
        return next(await deleteSome(ctx, 'coreLeases'), null, 0)
      case 'leaseTokens':
        return next(await deleteSome(ctx, 'coreLeaseTokens'), null, 0)
      case 'stepTokens':
        return next(await deleteSome(ctx, 'stepTokens'), null, 0)
      case 'challenges':
        return next(await deleteSome(ctx, 'proofChallenges'), null, 0)
      case 'keyChallenges':
        return next(await deleteSome(ctx, 'keyChallenges'), null, 0)
      case 'tickets':
        return next(await deleteSome(ctx, 'signinTickets'), null, 0)
      case 'devices': {
        const page = await ctx.db.query('devices').paginate({ cursor, numItems: BATCH })
        const now = Date.now()
        for (const device of page.page) {
          if (!device.share && device.revokedAt) continue
          await ctx.db.patch(device._id, { share: undefined, revokedAt: device.revokedAt ?? now })
          await audit(ctx, { kind: 'system', id: 'restore' }, 'device.restore', device.deviceId)
        }
        return next(!page.isDone, page.continueCursor, 0)
      }
      case 'wraps': {
        // An incomplete snapshot deletes nothing (ADR §3, step 5).
        if (!args.snapshot.complete) return next(false, null, 0)
        const creds = new Map(args.snapshot.people.map((p) => [p.sub, new Set(p.cred)]))
        const page = await ctx.db.query('keyBackups').paginate({ cursor, numItems: BATCH })
        let deleted = 0
        for (const row of page.page) {
          if (row.kind !== 'passkey' || !row.credentialId) continue
          const member = await ctx.db
            .query('members')
            .withIndex('by_userId', (q) => q.eq('userId', row.userId))
            .unique()
          // Only members Core signs in; a local member's passkeys are Messages' own.
          if (!member?.identitySubject) continue
          const has = creds.get(member.identitySubject)
          if (has?.has(credentialHash(row.credentialId))) continue
          await ctx.db.delete(row._id)
          await audit(ctx, { kind: 'system', id: 'restore' }, 'identity.backup.passkey.restore', member.userId)
          deleted++
        }
        return next(!page.isDone, page.continueCursor, deleted)
      }
    }
  },
})

/**
 * Step 7's check, for project.sh: with the restore epoch `rep` current, nothing from before it
 * can be used. No lease or verified token (an old session token reaches nothing, and no claim of
 * one can succeed: its `rep` is old), no redeemed-token row (an old step token is refused by its
 * `rep`), no challenge, no device share (an old share can't be released, and its device is
 * revoked), and no command still queued, claimed or out (each pre-restore command is `unknown`).
 */
export const restoreCheck = internalQuery({
  args: {},
  returns: v.object({
    rep: v.union(v.number(), v.null()),
    leases: v.number(),
    leaseTokens: v.number(),
    challenges: v.number(),
    shares: v.number(),
    tickets: v.number(),
    unsettled: v.number(),
  }),
  handler: async (ctx) => {
    const count = async (table: 'coreLeases' | 'coreLeaseTokens' | 'proofChallenges' | 'signinTickets') =>
      (await ctx.db.query(table).take(1000)).length
    let shares = 0
    for await (const device of ctx.db.query('devices')) if (device.share) shares++
    let unsettled = 0
    for (const state of ['queued', 'claimed'] as const) {
      unsettled += (
        await ctx.db
          .query('outbox')
          .withIndex('by_state', (q) => q.eq('state', state))
          .take(1000)
      ).length
    }
    unsettled += (
      await ctx.db
        .query('outbox')
        .withIndex('by_expiry', (q) => q.eq('state', 'dispatched').gte('expiresAt', 0))
        .take(1000)
    ).length
    return {
      rep: currentRep(),
      leases: await count('coreLeases'),
      leaseTokens: await count('coreLeaseTokens'),
      challenges: await count('proofChallenges'),
      shares,
      tickets: await count('signinTickets'),
      unsettled,
    }
  },
})
