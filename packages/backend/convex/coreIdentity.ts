import { ConvexError, v } from 'convex/values'
import { internal } from './_generated/api'
import { internalMutation, internalQuery, mutation, query } from './_generated/server'
import {
  boundCaller,
  coreIssuer,
  currentRep,
  leaseOf,
  PROBE_SUBJECT,
  probeOn,
  redeemStepToken,
  SKEW_MS,
  STEP_OPS,
  type StepOp,
  verifySessionToken,
} from './lib/coreIdentity'

// Core identity (ADR 0016 of the v2 repository, §1–2): `claim` verifies each Messages token the
// client gets from Core, provisions the person's member by Core identity, records the token, and
// keeps a short lease per Core sign-in that live queries depend on. lib/coreIdentity.ts has the
// checks; lib/session.ts' `currentSession` binds every call to a token recorded here.

const refuse = (reason: string): never => {
  throw new ConvexError({ code: 'claimRefused', reason })
}

/** A new member's id: 32 lowercase hex characters, random, never changed after. */
function newUserId() {
  const bytes = new Uint8Array(16)
  crypto.getRandomValues(bytes)
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('')
}

/**
 * Claims a Messages token. The client calls it with each new token from Core, over HTTP with that
 * same token as its bearer, before it gives the token to its websocket, so no live query ever runs
 * on an unclaimed token. It:
 *
 * - verifies the token in full (lib/coreIdentity.ts) and that the bearer is that very token
 *   (`tid`, issuer, `sub` and `sid` equal to the caller's identity);
 * - refuses a token from another restore epoch, or of a generation older than any this person's
 *   member has seen (Core raises it on suspension, grant changes and the like);
 * - finds the member by Core identity `(iss, sub)`, never by email, or makes one with a fresh
 *   opaque `userId`; Convex has no unique constraint, so uniqueness rests on this mutation's
 *   serializable read of the index then insert (two racing claims conflict and one retries);
 * - records the token, and moves the sign-in's lease forward, monotonically: a token older than the
 *   lease's newest (another tab's, racing) is recorded for its own lifetime without moving it, so
 *   a replayed older token can't roll the role or access back; `expiresAt` is the newest token's
 *   `exp + 5 s` and never later, so replaying a token can't stretch it;
 * - schedules the lease's expiry for that version: a later job never deletes a newer lease.
 */
export const claim = mutation({
  args: { token: v.string() },
  returns: v.object({ userId: v.string(), version: v.number(), expiresAt: v.number(), changed: v.boolean() }),
  handler: async (ctx, { token }) => {
    const issuer = coreIssuer()
    if (!issuer) return refuse('Core identity is off')
    const identity = await ctx.auth.getUserIdentity()
    if (!identity) return refuse('no identity')
    const c = await verifySessionToken(token)
    if ('reason' in c) return refuse(c.reason)
    const { tid, sid } = identity as unknown as { tid?: unknown; sid?: unknown }
    if (tid !== c.tid) return refuse('the bearer is not this token')
    if (identity.issuer !== c.iss || identity.subject !== c.sub || sid !== c.sid) return refuse('not the caller')
    // Core's probe token (`project.sh core-auth-check`) is never anyone's: no member, no lease.
    if (c.sub === PROBE_SUBJECT) return refuse('reserved subject')
    if (c.rep !== currentRep()) return refuse('restore epoch')

    let member = await ctx.db
      .query('members')
      .withIndex('by_identity', (q) => q.eq('identityIssuer', c.iss).eq('identitySubject', c.sub))
      .unique()
    if (member && c.gen < (member.identityGeneration ?? 0)) return refuse('older generation')
    const lease = await leaseOf(ctx, c.iss, c.sub, c.sid)
    if (lease && c.gen < lease.gen) return refuse('older generation')

    const now = Date.now()
    const role = c.role === 'member' ? ('member' as const) : ('admin' as const)
    if (!member) {
      const id = await ctx.db.insert('members', {
        userId: newUserId(),
        role,
        identityIssuer: c.iss,
        identitySubject: c.sub,
        identityGeneration: c.gen,
        createdAt: now,
      })
      member = (await ctx.db.get(id))!
    }
    if (lease && lease.userId !== member.userId) return refuse('lease of another member')

    // Recorded whether or not it moves the lease: its bearer may be another tab's.
    const known = await ctx.db
      .query('coreLeaseTokens')
      .withIndex('by_tid', (q) => q.eq('tid', c.tid))
      .unique()
    if (known && (known.issuer !== c.iss || known.subject !== c.sub || known.sid !== c.sid)) {
      // Only Core's key makes a token, and Core mints a fresh tid each time (its unique issuance row).
      return refuse('tid already recorded for another sign-in')
    }
    if (!known) {
      await ctx.db.insert('coreLeaseTokens', {
        issuer: c.iss,
        subject: c.sub,
        sid: c.sid,
        tid: c.tid,
        gen: c.gen,
        rep: c.rep,
        exp: c.exp,
      })
    }
    // This sign-in's tokens past their end are dead weight.
    const mine = await ctx.db
      .query('coreLeaseTokens')
      .withIndex('by_key', (q) => q.eq('issuer', c.iss).eq('subject', c.sub).eq('sid', c.sid))
      .collect()
    for (const t of mine) if (t.exp * 1000 + SKEW_MS < now) await ctx.db.delete(t._id)

    const moves = !lease || c.gen > lease.gen || c.iat >= lease.lastIat
    if (!moves) return { userId: member.userId, version: lease.version, expiresAt: lease.expiresAt, changed: false }

    if (c.gen > (member.identityGeneration ?? 0) || member.role !== role) {
      await ctx.db.patch(member._id, { identityGeneration: Math.max(c.gen, member.identityGeneration ?? 0), role })
    }
    const expiresAt = c.exp * 1000 + SKEW_MS
    const version = (lease?.version ?? 0) + 1
    const row = {
      issuer: c.iss,
      subject: c.sub,
      sid: c.sid,
      userId: member.userId,
      gen: c.gen,
      rep: c.rep,
      lastIat: c.iat,
      expiresAt,
      version,
    }
    let leaseId = lease?._id
    if (leaseId) await ctx.db.patch(leaseId, row)
    else leaseId = await ctx.db.insert('coreLeases', row)
    await ctx.scheduler.runAt(expiresAt, internal.coreIdentity.expireLease, { id: leaseId, version })
    return { userId: member.userId, version, expiresAt, changed: true }
  },
})

/**
 * Ends a lease at its `expiresAt`, if it is still the version this job was scheduled for: deleting
 * it re-runs every live query of that sign-in, which then finds no lease. Its tokens go with it.
 */
export const expireLease = internalMutation({
  args: { id: v.id('coreLeases'), version: v.number() },
  returns: v.null(),
  handler: async (ctx, { id, version }) => {
    // Test stacks only: a scheduler that never deletes, to show what doesn't depend on it.
    if (probeOn('stall-expiry')) return null
    const lease = await ctx.db.get(id)
    if (!lease || lease.version !== version) return null
    await ctx.db.delete(id)
    const tokens = await ctx.db
      .query('coreLeaseTokens')
      .withIndex('by_key', (q) => q.eq('issuer', lease.issuer).eq('subject', lease.subject).eq('sid', lease.sid))
      .collect()
    for (const t of tokens) await ctx.db.delete(t._id)
    return null
  },
})

/**
 * The caller's Core sign-in as Messages sees it, live: signed in while its bearer is bound to the
 * live lease (lib/coreIdentity.ts), with the lease's version, which each claim that moves it
 * raises, so the client can tell its claim took. Signed out the moment the lease is deleted.
 */
export const viewer = query({
  args: {},
  returns: v.union(
    v.object({
      state: v.literal('signed-in'),
      userId: v.string(),
      sid: v.string(),
      version: v.number(),
      role: v.union(v.literal('admin'), v.literal('member')),
    }),
    v.object({ state: v.literal('signed-out'), reason: v.string() }),
  ),
  handler: async (ctx) => {
    const bound = await boundCaller(ctx)
    if (!bound.ok) return { state: 'signed-out' as const, reason: bound.reason }
    const member = await ctx.db
      .query('members')
      .withIndex('by_userId', (q) => q.eq('userId', bound.lease.userId))
      .unique()
    if (!member) return { state: 'signed-out' as const, reason: 'no member' }
    return {
      state: 'signed-in' as const,
      userId: member.userId,
      sid: bound.lease.sid,
      version: bound.lease.version,
      role: member.role,
    }
  },
})

/** For actions (lib/session.ts): the bound caller's lease and token ends, or null. */
export const boundSession = internalQuery({
  args: {},
  returns: v.union(v.null(), v.object({ userId: v.string(), sid: v.string(), expiresAt: v.number(), exp: v.number() })),
  handler: async (ctx) => {
    const bound = await boundCaller(ctx)
    if (!bound.ok) return null
    return { userId: bound.lease.userId, sid: bound.lease.sid, expiresAt: bound.lease.expiresAt, exp: bound.token.exp }
  },
})

/** A sign-in's lease, for operations (`convex run`): its version and end, or null once ended. */
export const leaseState = internalQuery({
  args: { issuer: v.string(), subject: v.string(), sid: v.string() },
  returns: v.union(v.null(), v.object({ version: v.number(), expiresAt: v.number() })),
  handler: async (ctx, { issuer, subject, sid }) => {
    const lease = await leaseOf(ctx, issuer, subject, sid)
    return lease ? { version: lease.version, expiresAt: lease.expiresAt } : null
  },
})

/**
 * The restore epoch this deployment's functions read now (its settings, never a backup): the
 * verifier's acknowledgment project.sh waits for after it moves the epoch (ADR §3, step 4).
 */
export const epoch = internalQuery({
  args: {},
  returns: v.union(v.null(), v.number()),
  handler: async () => currentRep(),
})

/**
 * Whether any member has a Core identity: someone has opened native Messages here. A v2 install's
 * `project.sh trust-init` (ADR 0016 of the v2 repository, phase 3 plan, gap 15) mints the bridge
 * trust marker only when none has, so a restored database (which holds its Core members) never
 * passes for a new install. Read with the admin key (`deploy/trioditis admin-call`).
 */
export const anyCoreMember = internalQuery({
  args: {},
  returns: v.boolean(),
  handler: async (ctx) =>
    (await ctx.db
      .query('members')
      .withIndex('by_identity', (q) => q.gt('identityIssuer', ''))
      .first()) !== null,
})

/**
 * `project.sh core-auth-check` (ADR 0016 of the v2 repository, §5; it replaces `jwks-check` in core
 * mode): Core's probe token, as the bearer and as the argument, must get through Convex's own
 * `customJwt` check (the deployment's issuer, audience and `data:` key set) and through Messages'
 * own verification (`verifySessionToken`), naming the reserved probe subject. Nothing is provisioned
 * or recorded, and no other function accepts it (`claim` refuses the subject). Says which issuer it
 * checked against and both epochs, so a deployment whose epoch Core doesn't hold is told apart.
 */
export const probe = query({
  args: { token: v.string() },
  returns: v.object({ issuer: v.string(), rep: v.union(v.null(), v.number()), tokenRep: v.number() }),
  handler: async (ctx, { token }) => {
    const no = (reason: string): never => {
      throw new ConvexError({ code: 'probeRefused', reason })
    }
    const issuer = coreIssuer()
    if (!issuer) return no('Core identity is off')
    const identity = await ctx.auth.getUserIdentity()
    if (!identity) return no('the bearer was refused')
    const c = await verifySessionToken(token)
    if ('reason' in c) return no(c.reason)
    if (c.sub !== PROBE_SUBJECT) return no('not a probe')
    const { tid } = identity as unknown as { tid?: unknown }
    if (tid !== c.tid || identity.issuer !== c.iss || identity.subject !== c.sub) return no('not the caller')
    return { issuer, rep: currentRep(), tokenRep: c.rep }
  },
})

/** Step tokens past their end can't be redeemed anyway; their rows go after a margin. */
export const pruneStepTokens = internalMutation({
  args: {},
  returns: v.null(),
  handler: async (ctx) => {
    const before = Math.floor(Date.now() / 1000) - 300
    const old = await ctx.db
      .query('stepTokens')
      .withIndex('by_exp', (q) => q.lt('exp', before))
      .take(500)
    for (const row of old) await ctx.db.delete(row._id)
    return null
  },
})

/**
 * Test stacks only (lib/coreIdentity.ts' `probeOn('step')`): redeems a step token for `op` and
 * `ctx` as a privileged call would, and does nothing else. Phase 1's later slices replace it with
 * the real calls (setup, enroll, unlock, …), which redeem the same way.
 */
export const probeStep = mutation({
  args: { token: v.string(), op: v.string(), ctx: v.string() },
  returns: v.object({ sid: v.string(), version: v.number() }),
  handler: async (ctx, args) => {
    if (!probeOn('step')) throw new ConvexError({ code: 'notAvailable' })
    if (!(STEP_OPS as readonly string[]).includes(args.op)) throw new ConvexError({ code: 'stepRefused', reason: 'op' })
    const lease = await redeemStepToken(ctx, args.token, args.op as StepOp, args.ctx)
    return { sid: lease.sid, version: lease.version }
  },
})
