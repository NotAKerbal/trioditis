// Spike 1 (ADR 0016 phase 0): does the pinned self-hosted Convex take a Core-issued token through
// customJwt with a data: JWKS, which claims does it expose, and which tokens does it refuse?
// Usage: node spike1-tokens.mjs  (after run.sh up). Prints a JSON report; keys are never printed.
import { mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { CONVEX_URL, httpQuery, wsAuth } from './lib/convex.mjs'
import { loadKeys, mint, person, SITE_URL, STEP_AUD, STEP_TYP, unsigned } from './lib/tokens.mjs'

mkdirSync(join(import.meta.dirname, 'results'), { recursive: true })
const keys = await loadKeys(process.env.M0SPK_KEYS ?? join(import.meta.dirname, '.state/keys.json'))
const now = () => Math.floor(Date.now() / 1000)

const cases = [
  ['valid session token', () => mint(keys)],
  ['valid, second key (rotation: not in JWKS)', () => mint(keys, { key: 'session2' })],
  ['typ JWT', () => mint(keys, { header: { typ: 'JWT' } })],
  ['typ absent', () => mint(keys, { header: { typ: undefined } })],
  ['typ step (session aud and key)', () => mint(keys, { header: { typ: STEP_TYP } })],
  ['kid absent', () => mint(keys, { header: { kid: undefined } })],
  ['kid unknown, signed by session key', () => mint(keys, { header: { kid: 'nope' } })],
  ['kid known, wrong key (rogue)', () => mint(keys, { key: 'rogue' })],
  ['key not in JWKS (unknown kid)', () => mint(keys, { key: 'unknown' })],
  ['alg none', async () => unsigned({ iss: 'x' })],
  ['iss wrong', () => mint(keys, { claims: { iss: 'https://homev2.isaacstuff.com' } })],
  ['iss trailing slash', () => mint(keys, { claims: { iss: `${SITE_URL}/` } })],
  ['aud wrong (pass audience)', () => mint(keys, { claims: { aud: 'trioditis:app:messages' } })],
  ['aud step', () => mint(keys, { claims: { aud: STEP_AUD } })],
  ['aud array incl. right one', () => mint(keys, { claims: { aud: ['x', 'trioditis:messages'] } })],
  ['aud absent', () => mint(keys, { claims: { aud: undefined } })],
  ['sub absent', () => mint(keys, { claims: { sub: undefined } })],
  ['step token (step typ, aud, key)', () => mint(keys, { kind: 'step' })],
  [
    'step token signed with session key',
    () => mint(keys, { kind: 'step', key: 'session', header: { kid: keys.session.kid } }),
  ],
  ['step aud, session typ+key', () => mint(keys, { claims: { aud: STEP_AUD, op: 'unlock' } })],
  ['session aud, step key+typ', () => mint(keys, { kind: 'step', claims: { aud: 'trioditis:messages' } })],
]
// Expiry leeway: exp in the past by s seconds (iat = exp - 120).
for (const s of [1, 5, 10, 30, 59, 61, 90, 120, 300]) {
  cases.push([`expired ${s}s ago`, () => mint(keys, { claims: { iat: now() - 120 - s, exp: now() - s } })])
}
// Clock skew: iat (and exp = iat + 120) in the future by s seconds.
for (const s of [5, 30, 60, 61, 120, 300, 3600]) {
  cases.push([`iat ${s}s in the future`, () => mint(keys, { claims: { iat: now() + s, exp: now() + s + 120 } })])
}
for (const s of [30, 120]) {
  cases.push([`nbf ${s}s in the future`, () => mint(keys, { claims: { nbf: now() + s } })])
}
// Lifetime: does Convex cap exp - iat?
cases.push(['lifetime 1 h', () => mint(keys, { claims: { exp: now() + 3600 } })])
cases.push(['lifetime 1 year', () => mint(keys, { claims: { exp: now() + 365 * 86400 } })])
cases.push(['exp absent', () => mint(keys, { claims: { exp: undefined } })])
cases.push(['iat absent', () => mint(keys, { claims: { iat: undefined } })])

const WS_TIMEOUT_MS = Number(process.env.WS_TIMEOUT_MS ?? 15_000)
const report = { convexUrl: CONVEX_URL, at: new Date().toISOString(), wsTimeoutMs: WS_TIMEOUT_MS, cases: [] }
async function run([name, make]) {
  const token = await make()
  const [http, ws] = await Promise.all([httpQuery(token), wsAuth(token, CONVEX_URL, WS_TIMEOUT_MS)])
  return {
    name,
    http: http.ok ? (http.value ? 'accepted' : 'anonymous') : `refused: ${http.error}`,
    // Accepted only on onChange(true) and an identity from whoami; otherwise how it ended.
    ws: ws.source === 'onChange:true' && ws.identity ? 'accepted' : `not authenticated (${ws.source})`,
    wsSource: ws.source,
    wsElapsedMs: ws.elapsedMs,
    wsEvents: ws.events,
  }
}
for (let i = 0; i < cases.length; i += 8) {
  report.cases.push(...(await Promise.all(cases.slice(i, i + 8).map(run))))
}
const refused = report.cases.filter((c) => c.wsSource !== 'onChange:true')
report.wsRefusals = {
  n: refused.length,
  bySource: Object.fromEntries(
    ['timeout', 'onChange:false'].map((s) => [s, refused.filter((c) => c.wsSource === s).length]),
  ),
  onChangeFalseElapsedMs: refused.filter((c) => c.wsSource === 'onChange:false').map((c) => c.wsElapsedMs),
  fetchTokenCalls: [...new Set(refused.map((c) => c.wsEvents.filter((e) => e.event === 'fetchToken').length))],
}
// What Convex reports as the issuer for a trailing-slash token (it is accepted at the door).
const slash = await httpQuery(await mint(keys, { claims: { iss: `${SITE_URL}/` } }))
report.trailingSlashIdentityIssuer = slash.ok ? slash.value?.issuer : slash.error

// Which claims the function interface exposes, and how.
const who = person()
const valid = await mint(keys, { person: who })
const identity = (await httpQuery(valid)).value
report.exposedIdentity =
  identity &&
  Object.fromEntries(
    Object.entries(identity).map(([k, v]) => [
      k,
      k === 'tokenIdentifier' || k === 'subject' || k === 'sid' || k === 'jti' || k === 'tid' || k === 'cred'
        ? `<${typeof v}>`
        : v,
    ]),
  )
report.exposedTypes =
  identity && Object.fromEntries(Object.entries(identity).map(([k, v]) => [k, Array.isArray(v) ? 'array' : typeof v]))
report.credRoundTrip = Array.isArray(identity?.cred) ? 'array of strings' : typeof identity?.cred
report.typVisible = identity ? 'typ' in identity || 'kid' in identity : null
// The bearer binding needs one per-token value functions can see: jti is hidden, a custom tid isn't.
report.jtiVisible = identity ? 'jti' in identity : null
report.tidVisible = identity ? typeof identity.tid === 'string' : null

// Most of this spike characterizes Convex (recorded, not asserted). What the design relies on is
// checked, so a Convex change that breaks it fails the run: a valid token accepted both ways, and
// tid visible to functions.
const failures = []
const validCase = report.cases.find((c) => c.name === 'valid session token')
if (!validCase || validCase.http !== 'accepted' || validCase.ws !== 'accepted')
  failures.push('a valid token was not accepted')
if (report.tidVisible !== true) failures.push('tid is not visible to functions')
report.failures = failures
writeFileSync(join(import.meta.dirname, 'results/spike1.json'), `${JSON.stringify(report, null, 2)}\n`)
if (failures.length) console.error(`spike1: ${failures.join('; ')}`)
process.exit(failures.length ? 1 : 0)
