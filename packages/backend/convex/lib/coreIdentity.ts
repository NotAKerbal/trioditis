import { ConvexError } from 'convex/values'
import { createLocalJWKSet, jwtVerify } from 'jose'
import type { Doc } from '../_generated/dataModel'
import type { MutationCtx, QueryCtx } from '../_generated/server'

// Signing in with Trioditis Core (docs: ADR 0016 of the v2 repository, §1–2). A household's
// Core issues a short-lived Messages token to each person it grants Messages; the client claims
// it here (`coreIdentity.claim`) before it uses it, and every call is then bound to a token this
// code verified itself. Convex's own check of a `customJwt` token (auth.config.ts) proves too
// little: it ignores the header's `typ`, caps no lifetime, needs no `iat`, accepts an audience
// array and the issuer with a trailing slash, and functions never see `iat`, `exp`, `jti` or the
// header. So `claim` checks all of that with jose and records the token by `tid` (the `jti`
// again, as a custom claim: the one per-token value functions can see), and `boundCaller` finds
// the caller's own recorded token on every call.

export const SESSION_AUD = 'trioditis:messages'
export const SESSION_TYP = 'trioditis-messages+jwt'
export const STEP_AUD = 'trioditis:messages:step'
export const STEP_TYP = 'trioditis-messages-step+jwt'
/** Clock skew and grace, either way: Core and every verifier read one clock (ADR §2). */
export const SKEW_S = 5
export const SKEW_MS = SKEW_S * 1000
export const SESSION_LIFETIME_S = 120
export const STEP_LIFETIME_S = 60
/** What a privileged call can ask a step token for (ADR §1). */
export const STEP_OPS = [
  'setup',
  'enroll',
  'unlock',
  'approve',
  'backup',
  'pin',
  'revoke',
  'rotate',
  'bind',
  'send',
  'connect',
  'login-browser',
  'reset',
] as const
export type StepOp = (typeof STEP_OPS)[number]

const TOKEN_ID = /^[A-Za-z0-9_-]{16,64}$/
const SID = /^[A-Za-z0-9_-]{22}$/
const SUBJECT = /^[A-Za-z0-9_-]{1,64}$/
const CRED = /^[A-Za-z0-9_-]{22}$/
const STEP_CTX = /^[A-Za-z0-9_-]{16,128}$/
const ROLES = ['owner', 'admin', 'member'] as const
/** The inert issuer a `local` install sets (auth.config.ts): never a Core's. */
export const INERT_ISSUER = 'https://core-identity-off.invalid'

/** `core` once project.sh has applied Core identity; `local` (Messages' own accounts) otherwise. */
export function identityMode(): 'core' | 'local' {
  return process.env.TRIODITIS_IDENTITY === 'core' ? 'core' : 'local'
}

/**
 * In core mode the service itself refuses what Core owns (ADR 0016 of the v2 repository, §1 and
 * §10.8): local accounts and their administration, password resets, impersonation and MCP. Every
 * such function calls this first, so the refusal holds whatever page or host the call came from.
 */
export function refuseInCoreMode() {
  if (identityMode() === 'core') throw new ConvexError({ code: 'notInCoreMode', message: 'Not available here.' })
}

/**
 * The subject of Core's probe token (`project.sh core-auth-check`, ADR §5): reserved, never a Core
 * person's (those are Convex ids, 31 characters or more), and never provisioned: `claim` refuses it,
 * so a probe token reaches nothing but `coreIdentity.probe`.
 */
export const PROBE_SUBJECT = 'probe'

/** The Core this deployment trusts (its SITE_URL origin), or null when Core identity is off. */
export function coreIssuer(): string | null {
  const issuer = process.env.TRIODITIS_CORE_ISSUER
  if (identityMode() !== 'core' || !issuer || issuer === INERT_ISSUER) return null
  return issuer
}

/**
 * Messages' restore epoch (ADR §3, "Backups and restore"), from the deployment's settings, which
 * project.sh owns and no backup holds. Null (every Core token refused) when it isn't a positive
 * integer.
 */
export function currentRep(): number | null {
  const raw = process.env.TRIODITIS_RESTORE_EPOCH ?? ''
  return /^[1-9][0-9]{0,8}$/.test(raw) ? Number(raw) : null
}

/** A Core reached over plain HTTP on this machine's loopback: only ever a test stack's. */
const LOOPBACK_ISSUER = /^http:\/\/(localhost|127\.0\.0\.1)(:[0-9]{1,5})?$/

/**
 * Test stacks only: whether this deployment offers a test probe (`probeStep`, an expiry job that
 * deletes nothing, or phase 2's connected-account fixture, `demo.seedFixture`). Three things must
 * all hold, so no single stray variable turns one on: `TRIODITIS_TEST_PROBES` names it, `TRIODITIS_TEST_STACK` is `1`, and the Core this deployment
 * trusts is on plain-HTTP loopback, which a household's Core never is (its browsers need HTTPS
 * for passkeys and `__Host-` cookies). And every normal deploy removes both variables
 * (deploy/scripts/deploy-functions.sh, scripts/dev.mjs), so one set earlier never survives it.
 */
export function probeOn(name: 'step' | 'stall-expiry' | 'fixture'): boolean {
  if (process.env.TRIODITIS_TEST_STACK !== '1') return false
  if (!LOOPBACK_ISSUER.test(coreIssuer() ?? '')) return false
  return (process.env.TRIODITIS_TEST_PROBES ?? '').split(',').includes(name)
}

const jwksCache = new Map<string, ReturnType<typeof createLocalJWKSet>>()
/** A key set from a `data:` URI (base64 JSON), as project.sh writes Core's public keys. */
function keySet(raw: string | undefined) {
  if (!raw) return null
  let keys = jwksCache.get(raw)
  if (!keys) {
    try {
      const comma = raw.indexOf(',')
      if (!raw.startsWith('data:application/json;base64,') || comma < 0) return null
      keys = createLocalJWKSet(JSON.parse(atob(raw.slice(comma + 1))))
    } catch {
      return null
    }
    jwksCache.set(raw, keys)
  }
  return keys
}

export type SessionClaims = {
  iss: string
  sub: string
  sid: string
  tid: string
  gen: number
  rep: number
  role: (typeof ROLES)[number]
  authTime: number
  cred: string[]
  iat: number
  exp: number
}

export type StepClaims = {
  iss: string
  sub: string
  sid: string
  jti: string
  gen: number
  rep: number
  op: StepOp
  ctx: string
  /**
   * When the Core sign-in it was issued for signed in (s); for `reset`, when the person verified
   * again in Core.
   */
  authTime: number
  /** `reset` only: how the person verified again in Core (`pwd`, `hwk`). */
  amr: string[] | null
  iat: number
  exp: number
}

/** `setup` needs a Core sign-in this recent (ADR §1, Fresh verification). */
export const SETUP_AUTH_MAX_S = 10 * 60
/** `reset` needs the person to have verified again in Core this recently (ADR §1). */
export const RESET_VERIFY_MAX_S = 2 * 60
/** The verification methods a `reset` accepts: a password, or a passkey with user verification. */
const FRESH_AMR = ['pwd', 'hwk']

/**
 * A refusal's reason, from jose's error: its code and the claim it names, never a value the
 * token carried (refusals reach logs and the caller, and the token is a bearer credential).
 */
function joseReason(error: unknown) {
  const e = error as { code?: unknown; claim?: unknown }
  const code = typeof e.code === 'string' ? e.code : 'invalid'
  const claim = typeof e.claim === 'string' && /^[a-z_]{1,16}$/.test(e.claim) ? ` ${e.claim}` : ''
  return `${code}${claim}`
}

const isInt = (value: unknown): value is number => Number.isSafeInteger(value)

/** The header and timing checks session and step tokens share, after jose's signature check. */
function commonChecks(
  header: Record<string, unknown>,
  payload: Record<string, unknown>,
  maxLifetime: number,
  now: number,
): string | null {
  if (typeof header.kid !== 'string' || header.kid.length === 0) return 'kid absent'
  if (typeof payload.aud !== 'string') return 'aud not one string'
  const { iat, exp } = payload
  if (!isInt(iat) || !isInt(exp)) return 'iat or exp not integers'
  const life = exp - iat
  if (life <= 0 || life > maxLifetime) return 'lifetime'
  if (iat > now + SKEW_S) return 'iat in the future'
  if (exp < now - SKEW_S) return 'expired'
  if (typeof payload.sub !== 'string' || !SUBJECT.test(payload.sub)) return 'sub'
  if (typeof payload.sid !== 'string' || !SID.test(payload.sid)) return 'sid'
  if (typeof payload.jti !== 'string' || !TOKEN_ID.test(payload.jti)) return 'jti'
  if (!isInt(payload.gen) || payload.gen < 0) return 'gen'
  if (!isInt(payload.rep) || payload.rep < 1) return 'rep'
  return null
}

/**
 * A Messages session token, verified in full: signature by a key of Core's session key set (by
 * `kid`), the session `typ`, the exact issuer, the one audience, every claim present and typed,
 * `exp - iat` at most 120 s, 5 s of skew either way, and `tid` equal to `jti`. The claims, or the
 * reason it was refused.
 */
export async function verifySessionToken(
  token: string,
  nowMs = Date.now(),
): Promise<SessionClaims | { reason: string }> {
  const issuer = coreIssuer()
  const keys = keySet(process.env.TRIODITIS_CORE_JWKS)
  if (!issuer || !keys) return { reason: 'Core identity is off' }
  if (typeof token !== 'string' || token.length > 8192) return { reason: 'malformed' }
  let payload: Record<string, unknown>
  let header: Record<string, unknown>
  try {
    const verified = await jwtVerify(token, keys, {
      issuer,
      audience: SESSION_AUD,
      typ: SESSION_TYP,
      algorithms: ['ES256'],
      maxTokenAge: SESSION_LIFETIME_S,
      clockTolerance: SKEW_S,
      currentDate: new Date(nowMs),
      requiredClaims: ['iat', 'exp', 'jti', 'sub', 'sid', 'gen', 'rep', 'role', 'tid', 'auth_time', 'cred'],
    })
    payload = verified.payload as Record<string, unknown>
    header = verified.protectedHeader as Record<string, unknown>
  } catch (error) {
    return { reason: joseReason(error) }
  }
  const now = Math.floor(nowMs / 1000)
  const problem = commonChecks(header, payload, SESSION_LIFETIME_S, now)
  if (problem) return { reason: problem }
  if (payload.tid !== payload.jti) return { reason: 'tid is not the jti' }
  if ('op' in payload || 'ctx' in payload) return { reason: 'step claims in a session token' }
  const role = payload.role
  if (typeof role !== 'string' || !(ROLES as readonly string[]).includes(role)) return { reason: 'role' }
  const authTime = payload.auth_time
  if (!isInt(authTime) || authTime > (payload.iat as number) + SKEW_S) return { reason: 'auth_time' }
  const cred = payload.cred
  if (!Array.isArray(cred) || cred.length > 32 || !cred.every((c) => typeof c === 'string' && CRED.test(c))) {
    return { reason: 'cred' }
  }
  return {
    iss: payload.iss as string,
    sub: payload.sub as string,
    sid: payload.sid as string,
    tid: payload.jti as string,
    gen: payload.gen as number,
    rep: payload.rep as number,
    role: role as SessionClaims['role'],
    authTime,
    cred: cred as string[],
    iat: payload.iat as number,
    exp: payload.exp as number,
  }
}

/**
 * A step token (ADR §1), verified in full on a path of its own: Core's step key set, the step
 * `typ` and audience, `exp - iat` at most 60 s, 5 s of skew either way, `op` known, `ctx` typed.
 * Whether it fits the call and the caller is the redeemer's to check.
 */
export async function verifyStepToken(token: string, nowMs = Date.now()): Promise<StepClaims | { reason: string }> {
  const issuer = coreIssuer()
  const keys = keySet(process.env.TRIODITIS_CORE_STEP_JWKS)
  if (!issuer || !keys) return { reason: 'Core identity is off' }
  if (typeof token !== 'string' || token.length > 8192) return { reason: 'malformed' }
  let payload: Record<string, unknown>
  let header: Record<string, unknown>
  try {
    const verified = await jwtVerify(token, keys, {
      issuer,
      audience: STEP_AUD,
      typ: STEP_TYP,
      algorithms: ['ES256'],
      maxTokenAge: STEP_LIFETIME_S,
      clockTolerance: SKEW_S,
      currentDate: new Date(nowMs),
      requiredClaims: ['iat', 'exp', 'jti', 'sub', 'sid', 'gen', 'rep', 'op', 'ctx', 'auth_time'],
    })
    payload = verified.payload as Record<string, unknown>
    header = verified.protectedHeader as Record<string, unknown>
  } catch (error) {
    return { reason: joseReason(error) }
  }
  const now = Math.floor(nowMs / 1000)
  const problem = commonChecks(header, payload, STEP_LIFETIME_S, now)
  if (problem) return { reason: problem }
  if ('tid' in payload) return { reason: 'tid in a step token' }
  const op = payload.op
  if (typeof op !== 'string' || !(STEP_OPS as readonly string[]).includes(op)) return { reason: 'op' }
  if (typeof payload.ctx !== 'string' || !STEP_CTX.test(payload.ctx)) return { reason: 'ctx' }
  const authTime = payload.auth_time
  if (!isInt(authTime) || authTime > (payload.iat as number) + SKEW_S) return { reason: 'auth_time' }
  let amr: string[] | null = null
  if ('amr' in payload) {
    const raw = payload.amr
    if (!Array.isArray(raw) || raw.length < 1 || raw.length > 4) return { reason: 'amr' }
    if (!raw.every((m) => typeof m === 'string' && /^[a-z]{2,8}$/.test(m))) return { reason: 'amr' }
    amr = raw as string[]
  }
  return {
    amr,
    iss: payload.iss as string,
    sub: payload.sub as string,
    sid: payload.sid as string,
    jti: payload.jti as string,
    gen: payload.gen as number,
    rep: payload.rep as number,
    op: op as StepOp,
    ctx: payload.ctx,
    authTime,
    iat: payload.iat as number,
    exp: payload.exp as number,
  }
}

export function leaseOf(ctx: QueryCtx, issuer: string, subject: string, sid: string) {
  return ctx.db
    .query('coreLeases')
    .withIndex('by_key', (q) => q.eq('issuer', issuer).eq('subject', subject).eq('sid', sid))
    .unique()
}

export type Bound =
  { ok: true; lease: Doc<'coreLeases'>; token: Doc<'coreLeaseTokens'> } | { ok: false; reason: string }

/**
 * The caller, bound (ADR §1): a Core identity of the trusted issuer, the live lease of its exact
 * `(iss, sub, sid)`, and the token its bearer's `tid` names, which `claim` verified, of that same
 * sign-in, at the lease's current `gen` and `rep`, with the restore epoch current. A token Convex
 * accepts but `claim` never verified (a wrong `typ`, no `iat`, a year's lifetime, an audience
 * array, a trailing-slash issuer, no `tid`) finds nothing here. Reads use this as it is: they end
 * when the lease row is deleted, which re-runs them. Writes and admissions add the clock
 * (`liveCaller`).
 */
export async function boundCaller(ctx: QueryCtx): Promise<Bound> {
  const issuer = coreIssuer()
  if (!issuer) return { ok: false, reason: 'Core identity is off' }
  const identity = await ctx.auth.getUserIdentity()
  if (!identity) return { ok: false, reason: 'no identity' }
  if (identity.issuer !== issuer) return { ok: false, reason: 'not Core' }
  const { tid, sid } = identity as unknown as { tid?: unknown; sid?: unknown }
  if (typeof tid !== 'string' || typeof sid !== 'string') return { ok: false, reason: 'no tid' }
  const lease = await leaseOf(ctx, issuer, identity.subject, sid)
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
  // The generation is the person's scope (ADR §2): once any sign-in of theirs claimed a newer
  // one (Core raised it on a suspension, a grant or role change, a password or passkey change),
  // every lease still at an older one reaches nothing, whichever sign-in it is.
  const member = await ctx.db
    .query('members')
    .withIndex('by_userId', (q) => q.eq('userId', lease.userId))
    .unique()
  if (!member || lease.gen < (member.identityGeneration ?? 0)) return { ok: false, reason: 'older generation' }
  return { ok: true, lease, token }
}

/** Whether a bound caller's lease and token are both still within their ends, at `nowMs`. */
export function stillLive(lease: { expiresAt: number }, token: { exp: number }, nowMs: number) {
  if (lease.expiresAt < nowMs) return 'lease expired'
  if (token.exp * 1000 + SKEW_MS < nowMs) return 'token expired'
  return null
}

/** `boundCaller` plus the clock, for mutations and admissions. */
export async function liveCaller(ctx: QueryCtx): Promise<Bound> {
  const bound = await boundCaller(ctx)
  if (!bound.ok) return bound
  const ended = stillLive(bound.lease, bound.token, Date.now())
  return ended ? { ok: false, reason: ended } : bound
}

/** What a refused step token is thrown as: `code` for the client, `reason` for whoever reads it. */
export const STEP_REFUSED = 'stepRefused'

/**
 * Redeems a step token for one privileged call (ADR §1), in the caller's own mutation, so its
 * `jti` can't be used twice (concurrent redemptions: the mutations conflict on the `stepTokens`
 * row and exactly one commits) or for anything else. The caller must be bound to a live lease, and
 * the token must name that lease's `(iss, sub, sid, gen, rep)`, this `op` and this `ctx` (a hash
 * of the call's own arguments). `setup` also needs the Core sign-in to be at most 10 minutes old
 * (`auth_time`). Returns the caller's lease; throws `stepRefused` otherwise.
 */
export async function redeemStepToken(
  ctx: MutationCtx,
  token: string,
  op: StepOp,
  opCtx: string,
): Promise<Doc<'coreLeases'>> {
  const caller = await liveCaller(ctx)
  if (!caller.ok) throw new ConvexError({ code: STEP_REFUSED, reason: `caller: ${caller.reason}` })
  const step = await verifyStepToken(token)
  if ('reason' in step) throw new ConvexError({ code: STEP_REFUSED, reason: step.reason })
  if (step.op !== op) throw new ConvexError({ code: STEP_REFUSED, reason: 'op' })
  if (step.ctx !== opCtx) throw new ConvexError({ code: STEP_REFUSED, reason: 'ctx' })
  if (op === 'setup' && step.authTime < Math.floor(Date.now() / 1000) - SETUP_AUTH_MAX_S - SKEW_S) {
    throw new ConvexError({ code: STEP_REFUSED, reason: 'auth_time' })
  }
  // `reset` (a new identity): a fresh verification in Core, its method and time in the token.
  if (op === 'reset') {
    if (!step.amr || !step.amr.some((m) => FRESH_AMR.includes(m))) {
      throw new ConvexError({ code: STEP_REFUSED, reason: 'amr' })
    }
    if (step.authTime < Math.floor(Date.now() / 1000) - RESET_VERIFY_MAX_S - SKEW_S) {
      throw new ConvexError({ code: STEP_REFUSED, reason: 'auth_time' })
    }
  }
  const lease = caller.lease
  if (
    step.iss !== lease.issuer ||
    step.sub !== lease.subject ||
    step.sid !== lease.sid ||
    step.gen !== lease.gen ||
    step.rep !== lease.rep
  ) {
    throw new ConvexError({ code: STEP_REFUSED, reason: 'not the live lease' })
  }
  const used = await ctx.db
    .query('stepTokens')
    .withIndex('by_jti', (q) => q.eq('jti', step.jti))
    .unique()
  if (used) throw new ConvexError({ code: STEP_REFUSED, reason: 'replayed' })
  await ctx.db.insert('stepTokens', { jti: step.jti, exp: step.exp })
  return lease
}
