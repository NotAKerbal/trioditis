import { ConvexError, v } from 'convex/values'
import { createLocalJWKSet, jwtVerify } from 'jose'
import { internal } from './_generated/api'
import type { QueryCtx } from './_generated/server'
import { internalMutation, mutation, query } from './_generated/server'

// Phase 0 spike functions (ADR 0016 §1–2). Not upstream's code: just enough to see what the
// pinned Convex does with a Core token, a lease, the binding of each call's bearer to a token
// `claim` verified, and step tokens.

const SESSION_AUD = 'trioditis:messages'
const SESSION_TYP = 'trioditis-messages+jwt'
const STEP_AUD = 'trioditis:messages:step'
const STEP_TYP = 'trioditis-messages-step+jwt'
/** Clock skew and grace, either way: all verifiers share VM 2150's clock (ADR §2). */
const SKEW_S = 5
const SESSION_LIFETIME_S = 120
const STEP_LIFETIME_S = 60
const TOKEN_ID = /^[A-Za-z0-9_-]{16,64}$/
const SID = /^[A-Za-z0-9_-]{22}$/
const ROLES = ['owner', 'admin', 'member']
/** Messages' current restore epoch (ADR §3); the spike has one. */
const currentRep = () => Number(process.env.CORE_REP ?? 1)

const refuse = (reason: string): never => {
  throw new ConvexError({ reason })
}

/** Everything Convex's function interface exposes about the caller. */
export const whoami = query({
  args: {},
  handler: async (ctx) => ctx.auth.getUserIdentity(),
})

function dataUriJwks(raw: string) {
  return createLocalJWKSet(JSON.parse(atob(raw.slice(raw.indexOf(',') + 1))))
}

type Claims = {
  iss: string
  sub: string
  sid: string
  jti: string
  gen: number
  rep: number
  role: string
  iat: number
  exp: number
}

/**
 * The strict check of a session token, in Messages' own code: everything Convex leaves unchecked
 * (header typ and kid, a single-string audience, exact issuer, iat present, exp - iat ≤ 120 s, 5 s
 * skew, every claim typed) and `tid` equal to `jti`, so the binding below names exactly this
 * token. Returns the claims or { reason }.
 */
async function verifiedSession(token: string): Promise<Claims | { reason: string }> {
  let payload: Record<string, unknown>
  let header: Record<string, unknown>
  try {
    const r = await jwtVerify(token, dataUriJwks(process.env.CORE_JWKS ?? ''), {
      issuer: process.env.CORE_ISSUER,
      audience: SESSION_AUD,
      typ: SESSION_TYP,
      algorithms: ['ES256'],
      maxTokenAge: SESSION_LIFETIME_S,
      clockTolerance: SKEW_S,
      requiredClaims: ['iat', 'exp', 'jti', 'sub', 'sid', 'gen', 'rep', 'role', 'tid'],
    })
    payload = r.payload as Record<string, unknown>
    header = r.protectedHeader as Record<string, unknown>
  } catch (error) {
    const e = error as { code?: string; claim?: string; message?: string }
    return { reason: `jose ${e.code ?? ''}${e.claim ? ` ${e.claim}` : ''}: ${String(e.message).slice(0, 80)}` }
  }
  const now = Date.now() / 1000
  const { iss, sub, sid, jti, tid, gen, rep, role, iat, exp, aud } = payload
  if (typeof header.kid !== 'string') return { reason: 'kid absent' }
  if (typeof aud !== 'string') return { reason: 'aud not one string' }
  if (!Number.isInteger(iat) || !Number.isInteger(exp)) return { reason: 'iat/exp not integers' }
  const life = (exp as number) - (iat as number)
  if (life <= 0 || life > SESSION_LIFETIME_S) return { reason: `lifetime ${life}` }
  if ((iat as number) > now + SKEW_S) return { reason: 'iat in the future' }
  if (typeof jti !== 'string' || !TOKEN_ID.test(jti) || tid !== jti) return { reason: 'jti/tid' }
  if (typeof sub !== 'string' || typeof sid !== 'string' || !SID.test(sid)) return { reason: 'sub/sid' }
  if (!Number.isInteger(gen) || !Number.isInteger(rep)) return { reason: 'gen/rep' }
  if (typeof role !== 'string' || !ROLES.includes(role)) return { reason: 'role' }
  return {
    iss: iss as string,
    sub,
    sid,
    jti,
    gen: gen as number,
    rep: rep as number,
    role,
    iat: iat as number,
    exp: exp as number,
  }
}

type Bound =
  | {
      ok: true
      identity: NonNullable<Awaited<ReturnType<QueryCtx['auth']['getUserIdentity']>>>
      lease: NonNullable<Awaited<ReturnType<typeof leaseOf>>>
      token: { tid: string; gen: number; rep: number; exp: number }
    }
  | { ok: false; reason: string }

function leaseOf(ctx: QueryCtx, issuer: string, subject: string, sid: string) {
  return ctx.db
    .query('coreLeases')
    .withIndex('by_key', (q) => q.eq('issuer', issuer).eq('subject', subject).eq('sid', sid))
    .unique()
}

/**
 * The caller, bound: its bearer token's `tid` names a token claim verified strictly, of this
 * caller's (iss, sub, sid), whose (gen, rep) are the live lease's. One indexed read more than
 * the lease alone. Queries use this; mutations and admissions use `live` (it adds the clock).
 * The lease is found by the identity's exact issuer, so a trailing-slash issuer finds none.
 */
async function bound(ctx: QueryCtx): Promise<Bound> {
  const identity = await ctx.auth.getUserIdentity()
  if (!identity) return { ok: false, reason: 'no identity' }
  const { tid, sid } = identity as unknown as { tid: unknown; sid: unknown }
  if (typeof tid !== 'string' || typeof sid !== 'string') return { ok: false, reason: 'no tid' }
  const lease = await leaseOf(ctx, identity.issuer, identity.subject, sid)
  if (!lease) return { ok: false, reason: 'no lease' }
  const token = await ctx.db
    .query('coreLeaseTokens')
    .withIndex('by_tid', (q) => q.eq('tid', tid))
    .unique()
  if (!token) return { ok: false, reason: 'token never claimed' }
  if (token.issuer !== lease.issuer || token.subject !== lease.subject || token.sid !== lease.sid) {
    return { ok: false, reason: 'token of another sign-in' }
  }
  if (token.gen !== lease.gen || token.rep !== lease.rep || lease.rep !== currentRep()) {
    return { ok: false, reason: 'generation or epoch' }
  }
  return { ok: true, identity, lease, token }
}

async function live(ctx: QueryCtx): Promise<Bound> {
  const b = await bound(ctx)
  if (!b.ok) return b
  const now = Date.now()
  if (b.lease.expiresAt < now) return { ok: false, reason: 'lease expired' }
  if (b.token.exp * 1000 + SKEW_S * 1000 < now) return { ok: false, reason: 'token expired' }
  return b
}

/**
 * The client calls this with each new token, over HTTP with that same token as its bearer,
 * before handing the token to its websocket (so no live query ever runs on an unclaimed token).
 * It verifies the token strictly, requires the bearer to be that token (`tid`), registers it,
 * and moves the lease forward: monotonic in iat and gen; the expiry job deletes only the
 * version it was scheduled for. An older token (another tab's, racing) is registered for its own
 * lifetime without moving the lease. `leaseMs` (spike only) shortens the lease for the lag test.
 */
export const claim = mutation({
  args: { token: v.string(), leaseMs: v.optional(v.number()), run: v.optional(v.string()) },
  handler: async (ctx, { token, leaseMs, run }) => {
    const identity = await ctx.auth.getUserIdentity()
    if (!identity) return refuse('signed out')
    const c = await verifiedSession(token)
    if ('reason' in c) return refuse(c.reason)
    const { tid, sid } = identity as unknown as { tid: unknown; sid: unknown }
    if (tid !== c.jti) return refuse('bearer is not this token')
    if (identity.issuer !== c.iss || identity.subject !== c.sub || sid !== c.sid) return refuse('not the caller')
    if (c.rep !== currentRep()) return refuse('restore epoch')
    const lease = await leaseOf(ctx, c.iss, c.sub, c.sid)
    if (lease && c.gen < lease.gen) return refuse('older generation')

    const now = Date.now()
    const known = await ctx.db
      .query('coreLeaseTokens')
      .withIndex('by_tid', (q) => q.eq('tid', c.jti))
      .unique()
    if (!known) {
      await ctx.db.insert('coreLeaseTokens', {
        issuer: c.iss,
        subject: c.sub,
        sid: c.sid,
        tid: c.jti,
        gen: c.gen,
        rep: c.rep,
        exp: c.exp,
      })
    }
    // This sign-in's tokens past their end are dead weight: drop them.
    const mine = await ctx.db
      .query('coreLeaseTokens')
      .withIndex('by_key', (q) => q.eq('issuer', c.iss).eq('subject', c.sub).eq('sid', c.sid))
      .collect()
    for (const t of mine) if (t.exp * 1000 + SKEW_S * 1000 < now) await ctx.db.delete(t._id)

    if (lease && c.gen === lease.gen && c.iat < lease.lastIat) {
      return { changed: false, version: lease.version, expiresAt: lease.expiresAt }
    }
    const expiresAt = leaseMs !== undefined ? now + leaseMs : c.exp * 1000 + SKEW_S * 1000
    const version = (lease?.version ?? 0) + 1
    const row = {
      issuer: c.iss,
      subject: c.sub,
      sid: c.sid,
      gen: c.gen,
      rep: c.rep,
      lastIat: c.iat,
      expiresAt,
      version,
    }
    let id = lease?._id
    if (id) await ctx.db.patch(id, row)
    else id = await ctx.db.insert('coreLeases', row)
    await ctx.scheduler.runAt(expiresAt, internal.spike.expireLease, { id, version, expiresAt, run: run ?? '' })
    return { changed: true, version, expiresAt }
  },
})

export const expireLease = internalMutation({
  args: { id: v.id('coreLeases'), version: v.number(), expiresAt: v.number(), run: v.string() },
  handler: async (ctx, { id, version, expiresAt, run }) => {
    const ranAt = Date.now()
    const lease = await ctx.db.get(id)
    const deleted = !!lease && lease.version === version
    if (lease && deleted) {
      await ctx.db.delete(id)
      const tokens = await ctx.db
        .query('coreLeaseTokens')
        .withIndex('by_key', (q) => q.eq('issuer', lease.issuer).eq('subject', lease.subject).eq('sid', lease.sid))
        .collect()
      for (const t of tokens) await ctx.db.delete(t._id)
    }
    await ctx.db.insert('expiryLog', {
      run,
      sid: lease?.sid ?? '',
      version,
      expiresAt,
      ranAt,
      deleted,
      ...(lease ? { currentVersion: lease.version } : {}),
    })
  },
})

/** Signed in only while the caller is bound to this sign-in's live lease (ADR §2, currentSession). */
export const viewer = query({
  args: {},
  handler: async (ctx) => {
    const b = await bound(ctx)
    if (!b.ok) return { state: 'signed-out' as const, reason: b.reason }
    return { state: 'signed-in' as const, version: b.lease.version, subject: b.identity.subject }
  },
})

export const bump = mutation({
  args: { name: v.string() },
  handler: async (ctx, { name }) => {
    const b = await live(ctx)
    if (!b.ok) return refuse(b.reason)
    const row = await ctx.db
      .query('counters')
      .withIndex('by_name', (q) => q.eq('name', name))
      .unique()
    if (row) await ctx.db.patch(row._id, { value: row.value + 1 })
    else await ctx.db.insert('counters', { name, value: 1 })
    return (row?.value ?? 0) + 1
  },
})

export const counter = query({
  args: { name: v.string() },
  handler: async (ctx, { name }) => {
    const b = await bound(ctx)
    if (!b.ok) return null
    const row = await ctx.db
      .query('counters')
      .withIndex('by_name', (q) => q.eq('name', name))
      .unique()
    return row?.value ?? 0
  },
})

/** Spike bookkeeping: synthetic data on an isolated stack, so no access check. */
export const expiryLog = query({
  args: { run: v.string() },
  handler: async (ctx, { run }) =>
    ctx.db
      .query('expiryLog')
      .withIndex('by_run', (q) => q.eq('run', run))
      .collect(),
})

export const seedInbox = mutation({
  args: { rows: v.array(v.bytes()) },
  handler: async (ctx, { rows }) => {
    const b = await live(ctx)
    if (!b.ok) return refuse(b.reason)
    const owner = b.identity.subject
    const old = await ctx.db
      .query('inbox')
      .withIndex('by_owner', (q) => q.eq('owner', owner))
      .collect()
    for (const row of old) await ctx.db.delete(row._id)
    for (const [n, sealed] of rows.entries()) await ctx.db.insert('inbox', { owner, n, sealed })
    return rows.length
  },
})

export const inbox = query({
  args: { limit: v.number() },
  handler: async (ctx, { limit }) => {
    const b = await bound(ctx)
    if (!b.ok) return null
    return ctx.db
      .query('inbox')
      .withIndex('by_owner', (q) => q.eq('owner', b.identity.subject))
      .take(limit)
  },
})

// ---- Step tokens (ADR 0016 §1), verified in Messages' own code --------------------------------
// A separate key, JWKS and audience from session tokens. Requirements, each tested: an
// authenticated caller bound to a live lease; the step key, typ and a kid; one-string audience;
// numeric iat and exp with exp - iat ≤ 60 s and 5 s tolerance (iat not ahead, exp not behind);
// (iss, sub, sid, gen, rep) equal to the caller's lease; op and ctx equal to the call's; a typed
// jti, redeemed in the same mutation (serializable, so one of any concurrent redemptions wins).

function stepKeys() {
  const raw = process.env.CORE_STEP_JWKS
  if (!raw) throw new Error('CORE_STEP_JWKS unset')
  return createLocalJWKSet(JSON.parse(raw))
}

export const verifyStep = mutation({
  args: { token: v.string(), op: v.string(), ctx: v.string() },
  handler: async (ctx, { token, op, ctx: opCtx }) => {
    const t0 = Date.now()
    const caller = await live(ctx)
    if (!caller.ok) return { ok: false, reason: `caller: ${caller.reason}` }
    let payload: Record<string, unknown>
    let header: Record<string, unknown>
    try {
      const r = await jwtVerify(token, stepKeys(), {
        issuer: process.env.CORE_ISSUER,
        audience: STEP_AUD,
        typ: STEP_TYP,
        algorithms: ['ES256'],
        maxTokenAge: STEP_LIFETIME_S,
        clockTolerance: SKEW_S,
        requiredClaims: ['iat', 'exp', 'jti', 'sub', 'sid', 'gen', 'rep', 'op', 'ctx'],
      })
      payload = r.payload as Record<string, unknown>
      header = r.protectedHeader as Record<string, unknown>
    } catch (error) {
      const e = error as { code?: string; claim?: string; message?: string }
      return { ok: false, reason: `jose ${e.code ?? ''}${e.claim ? ` ${e.claim}` : ''}`, ms: Date.now() - t0 }
    }
    const now = Date.now() / 1000
    const { iat, exp, jti, aud } = payload
    const fail = (reason: string) => ({ ok: false, reason, ms: Date.now() - t0 })
    if (typeof header.kid !== 'string') return fail('kid absent')
    if (typeof aud !== 'string') return fail('aud not one string')
    if (!Number.isInteger(iat) || !Number.isInteger(exp)) return fail('iat/exp not integers')
    const life = (exp as number) - (iat as number)
    if (life <= 0 || life > STEP_LIFETIME_S) return fail(`lifetime ${life}`)
    if ((iat as number) > now + SKEW_S) return fail('iat in the future')
    if (typeof jti !== 'string' || !TOKEN_ID.test(jti)) return fail('jti')
    if (payload.op !== op) return fail('op')
    if (payload.ctx !== opCtx) return fail('ctx')
    const l = caller.lease
    if (
      payload.iss !== l.issuer ||
      payload.sub !== l.subject ||
      payload.sid !== l.sid ||
      payload.gen !== l.gen ||
      payload.rep !== l.rep
    ) {
      return fail('not the live lease')
    }
    const used = await ctx.db
      .query('stepTokens')
      .withIndex('by_jti', (q) => q.eq('jti', jti))
      .unique()
    if (used) return fail('replayed')
    await ctx.db.insert('stepTokens', { jti, exp: exp as number })
    return { ok: true, kid: header.kid, ms: Date.now() - t0, lifetime: life }
  },
})

/** claim's strict check alone (no caller needed), so spike 1b can list what it refuses. */
export const verifySession = mutation({
  args: { token: v.string() },
  handler: async (_ctx, { token }) => {
    const c = await verifiedSession(token)
    return 'reason' in c ? { ok: false, reason: c.reason } : { ok: true }
  },
})
