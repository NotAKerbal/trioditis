import { defineSchema, defineTable } from 'convex/server'
import { v } from 'convex/values'

export default defineSchema({
  // ADR 0016 §2: one short-lived record per Core sign-in; live queries read it.
  coreLeases: defineTable({
    issuer: v.string(),
    subject: v.string(),
    sid: v.string(),
    gen: v.number(),
    rep: v.number(),
    lastIat: v.number(),
    expiresAt: v.number(),
    version: v.number(),
  }).index('by_key', ['issuer', 'subject', 'sid']),
  // ADR 0016 §1–2, the bearer binding: one row per session token that passed claim's strict
  // check, keyed by its `tid` claim (Core's jti, repeated as a custom claim because Convex exposes
  // only custom claims to functions). Every function finds the caller's own token here, so a
  // token Convex accepts but claim never verified (wrong typ, no iat, a year-long lifetime, an
  // audience array, a trailing-slash issuer) reaches nothing, even with a live lease's sub and sid.
  coreLeaseTokens: defineTable({
    issuer: v.string(),
    subject: v.string(),
    sid: v.string(),
    tid: v.string(),
    gen: v.number(),
    rep: v.number(),
    exp: v.number(),
  })
    .index('by_tid', ['tid'])
    .index('by_key', ['issuer', 'subject', 'sid']),
  // When each scheduled expiry ran, to separate scheduler lag from subscription lag.
  expiryLog: defineTable({
    run: v.string(),
    sid: v.string(),
    version: v.number(),
    expiresAt: v.number(),
    ranAt: v.number(),
    deleted: v.boolean(),
    // The lease's version when the job ran (absent: the lease was already gone).
    currentVersion: v.optional(v.number()),
  }).index('by_run', ['run']),
  stepTokens: defineTable({ jti: v.string(), exp: v.number() }).index('by_jti', ['jti']),
  counters: defineTable({ name: v.string(), value: v.number() }).index('by_name', ['name']),
  // Spike 6 (first-open proxy): sealed rows the worker opens.
  inbox: defineTable({ owner: v.string(), n: v.number(), sealed: v.bytes() }).index('by_owner', ['owner', 'n']),
})
