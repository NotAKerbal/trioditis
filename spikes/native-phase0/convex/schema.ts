import { defineSchema, defineTable } from 'convex/server'
import { v } from 'convex/values'

export default defineSchema({
  // ADR 0016 §2: one short-lived record per Core sign-in; live queries read it.
  coreLeases: defineTable({
    issuer: v.string(),
    subject: v.string(),
    sid: v.string(),
    gen: v.number(),
    lastIat: v.number(),
    expiresAt: v.number(),
    version: v.number(),
  }).index('by_key', ['issuer', 'subject', 'sid']),
  // When each scheduled expiry ran, to separate scheduler lag from subscription lag.
  expiryLog: defineTable({
    run: v.string(),
    sid: v.string(),
    version: v.number(),
    expiresAt: v.number(),
    ranAt: v.number(),
    deleted: v.boolean(),
  }).index('by_run', ['run']),
  stepTokens: defineTable({ jti: v.string(), exp: v.number() }).index('by_jti', ['jti']),
  counters: defineTable({ name: v.string(), value: v.number() }).index('by_name', ['name']),
  // Spike 6 (first-open proxy): sealed rows the worker opens.
  inbox: defineTable({ owner: v.string(), n: v.number(), sealed: v.bytes() }).index('by_owner', ['owner', 'n']),
})
