import { v } from 'convex/values'
import { createLocalJWKSet, jwtVerify } from 'jose'
import { internal } from './_generated/api'
import type { QueryCtx } from './_generated/server'
import { internalMutation, mutation, query } from './_generated/server'

// Phase 0 spike functions (ADR 0016 §1–2). Not upstream's code: just enough to see what the
// pinned Convex does with a Core token, a lease and its scheduled deletion.

/** Everything Convex's function interface exposes about the caller. */
export const whoami = query({
  args: {},
  handler: async (ctx) => ctx.auth.getUserIdentity(),
})

async function leaseFor(ctx: QueryCtx) {
  const identity = await ctx.auth.getUserIdentity()
  if (!identity) return { identity: null, lease: null }
  const sid = identity.sid as string | undefined
  if (typeof sid !== 'string') return { identity, lease: null }
  const lease = await ctx.db
    .query('coreLeases')
    .withIndex('by_key', (q) => q.eq('issuer', identity.issuer).eq('subject', identity.subject).eq('sid', sid))
    .unique()
  return { identity, lease }
}

/** The session token's own claims, checked in Messages' code (Convex exposes no iat or exp). */
async function verifiedSession(token: string) {
  const raw = process.env.CORE_JWKS ?? ''
  const jwks = createLocalJWKSet(JSON.parse(atob(raw.slice(raw.indexOf(',') + 1))))
  const { payload } = await jwtVerify(token, jwks, {
    issuer: process.env.CORE_ISSUER,
    audience: 'trioditis:messages',
    typ: 'trioditis-messages+jwt',
    algorithms: ['ES256'],
    maxTokenAge: 120,
    clockTolerance: 5,
  })
  const iat = payload.iat as number
  const exp = payload.exp as number
  if (typeof iat !== 'number' || typeof exp !== 'number' || exp - iat > 120) {
    throw new Error('lifetime')
  }
  return { ...payload, iat, exp }
}

/**
 * The client calls this after every token refresh, with that token: Convex hands functions only
 * custom claims, so the lease's iat and exp come from verifying the token here (and its sub and
 * sid must be the caller's). Monotonic in iat; the expiry job deletes only the version it was
 * scheduled for. `leaseMs` (spike only) shortens the lease so the lag test needn't wait.
 */
export const claim = mutation({
  args: { token: v.string(), leaseMs: v.optional(v.number()), run: v.optional(v.string()) },
  handler: async (ctx, { token, leaseMs, run }) => {
    const identity = await ctx.auth.getUserIdentity()
    if (!identity) throw new Error('signed out')
    const claims = await verifiedSession(token)
    const { sid, gen } = identity as unknown as { sid: string; gen: number }
    if (claims.sub !== identity.subject || claims.sid !== sid) throw new Error('not the caller')
    if (typeof sid !== 'string' || typeof gen !== 'number') throw new Error('bad claims')
    const { iat, exp } = claims
    const now = Date.now()
    const expiresAt = leaseMs !== undefined ? now + leaseMs : exp * 1000 + 5_000
    const { lease } = await leaseFor(ctx)
    if (lease && iat < lease.lastIat) {
      return { changed: false, version: lease.version, expiresAt: lease.expiresAt }
    }
    let id = lease?._id
    const version = (lease?.version ?? 0) + 1
    const row = { issuer: identity.issuer, subject: identity.subject, sid, gen, lastIat: iat, expiresAt, version }
    if (id) await ctx.db.patch(id, row)
    else id = await ctx.db.insert('coreLeases', row)
    await ctx.scheduler.runAt(expiresAt, internal.spike.expireLease, {
      id,
      version,
      expiresAt,
      run: run ?? '',
    })
    return { changed: true, version, expiresAt }
  },
})

export const expireLease = internalMutation({
  args: { id: v.id('coreLeases'), version: v.number(), expiresAt: v.number(), run: v.string() },
  handler: async (ctx, { id, version, expiresAt, run }) => {
    const ranAt = Date.now()
    const lease = await ctx.db.get(id)
    const deleted = !!lease && lease.version === version
    if (deleted) await ctx.db.delete(id)
    await ctx.db.insert('expiryLog', {
      run,
      sid: lease?.sid ?? '',
      version,
      expiresAt,
      ranAt,
      deleted,
    })
  },
})

/** Signed in only while this sign-in's lease exists (ADR 0016 §2, currentSession's Core branch). */
export const viewer = query({
  args: {},
  handler: async (ctx) => {
    const { identity, lease } = await leaseFor(ctx)
    if (!identity) return { state: 'no-identity' as const }
    if (!lease) return { state: 'signed-out' as const }
    return { state: 'signed-in' as const, version: lease.version, subject: identity.subject }
  },
})

export const bump = mutation({
  args: { name: v.string() },
  handler: async (ctx, { name }) => {
    const { lease } = await leaseFor(ctx)
    if (!lease) throw new Error('signed out')
    if (lease.expiresAt < Date.now()) throw new Error('lease expired')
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
    const { lease } = await leaseFor(ctx)
    if (!lease) return null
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
    const { identity, lease } = await leaseFor(ctx)
    if (!identity || !lease) throw new Error('signed out')
    const old = await ctx.db
      .query('inbox')
      .withIndex('by_owner', (q) => q.eq('owner', identity.subject))
      .collect()
    for (const row of old) await ctx.db.delete(row._id)
    for (const [n, sealed] of rows.entries()) {
      await ctx.db.insert('inbox', { owner: identity.subject, n, sealed })
    }
    return rows.length
  },
})

export const inbox = query({
  args: { limit: v.number() },
  handler: async (ctx, { limit }) => {
    const { identity, lease } = await leaseFor(ctx)
    if (!identity || !lease) return null
    return ctx.db
      .query('inbox')
      .withIndex('by_owner', (q) => q.eq('owner', identity.subject))
      .take(limit)
  },
})

// ---- Verifying a token in Messages' own code (ADR 0016 §1, step tokens) -------------------
// Convex exposes only custom claims to functions (no iat, exp, jti, aud) and doesn't check typ,
// so this checks whether jose runs inside a mutation, the redemption path step tokens need.
const STEP_AUD = 'trioditis:messages:step'
const STEP_TYP = 'trioditis-messages-step+jwt'

function stepKeys() {
  const raw = process.env.CORE_STEP_JWKS
  if (!raw) throw new Error('CORE_STEP_JWKS unset')
  return createLocalJWKSet(JSON.parse(raw))
}

export const verifyStep = mutation({
  args: { token: v.string(), op: v.string() },
  handler: async (ctx, { token, op }) => {
    const identity = await ctx.auth.getUserIdentity()
    const t0 = Date.now()
    try {
      const { payload, protectedHeader } = await jwtVerify(token, stepKeys(), {
        issuer: process.env.CORE_ISSUER,
        audience: STEP_AUD,
        typ: STEP_TYP,
        algorithms: ['ES256'],
        maxTokenAge: 60,
        clockTolerance: 30,
      })
      if (payload.op !== op) return { ok: false, reason: 'op' }
      if (identity && (payload.sub !== identity.subject || payload.sid !== identity.sid)) {
        return { ok: false, reason: 'not this sign-in' }
      }
      const used = await ctx.db
        .query('stepTokens')
        .withIndex('by_jti', (q) => q.eq('jti', payload.jti as string))
        .unique()
      if (used) return { ok: false, reason: 'replayed' }
      await ctx.db.insert('stepTokens', { jti: payload.jti as string, exp: payload.exp as number })
      return {
        ok: true,
        kid: protectedHeader.kid,
        ms: Date.now() - t0,
        lifetime: (payload.exp as number) - (payload.iat as number),
      }
    } catch (error) {
      return { ok: false, reason: String((error as Error).message).slice(0, 120), ms: Date.now() - t0 }
    }
  },
})

/** The session token checked again in a mutation: header typ, kid, lifetime, and iat. */
export const verifySession = mutation({
  args: { token: v.string() },
  handler: async (ctx, { token }) => {
    const identity = await ctx.auth.getUserIdentity()
    const raw = process.env.CORE_JWKS ?? ''
    const json = JSON.parse(atob(raw.slice(raw.indexOf(',') + 1)))
    try {
      const { payload } = await jwtVerify(token, createLocalJWKSet(json), {
        issuer: process.env.CORE_ISSUER,
        audience: 'trioditis:messages',
        typ: 'trioditis-messages+jwt',
        algorithms: ['ES256'],
        maxTokenAge: 120,
        clockTolerance: 30,
      })
      const same = !!identity && payload.sub === identity.subject && payload.sid === identity.sid
      return { ok: true, sameAsCaller: same, iat: payload.iat, exp: payload.exp }
    } catch (error) {
      return { ok: false, reason: String((error as Error).message).slice(0, 120) }
    }
  },
})
