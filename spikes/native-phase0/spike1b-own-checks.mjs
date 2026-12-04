// Spike 1, second part: the exact expiry and not-before leeway of the pinned Convex (HTTP path),
// and whether Messages' own code can verify tokens with jose inside a mutation (step tokens, and
// the session token's header and lifetime, which Convex leaves unchecked or unexposed).
import { mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { ConvexHttpClient } from 'convex/browser'
import { anyApi as api } from 'convex/server'
import { CONVEX_URL, httpQuery } from './lib/convex.mjs'
import { loadKeys, mint, person, SITE_URL, STEP_AUD, STEP_TYP } from './lib/tokens.mjs'

mkdirSync(join(import.meta.dirname, 'results'), { recursive: true })
const keys = await loadKeys(process.env.M0SPK_KEYS ?? join(import.meta.dirname, '.state/keys.json'))
const now = () => Math.floor(Date.now() / 1000)
const verdict = (r) => (r.ok ? (r.value ? 'accepted' : 'anonymous') : 'refused')
const report = { convexUrl: CONVEX_URL, at: new Date().toISOString(), expiredBy: {}, iatAhead: {}, nbfAhead: {} }

for (let s = 4; s <= 12; s++) {
  report.expiredBy[s] = verdict(await httpQuery(await mint(keys, { claims: { iat: now() - 120 - s, exp: now() - s } })))
}
for (const s of [4, 5, 6, 7, 8, 9, 10, 12, 15, 20, 29]) {
  report.iatAhead[s] = verdict(await httpQuery(await mint(keys, { claims: { iat: now() + s, exp: now() + s + 120 } })))
  report.nbfAhead[s] = verdict(await httpQuery(await mint(keys, { claims: { nbf: now() + s } })))
}

// jose inside mutations. The caller is bound first: claim with its own token, over HTTP.
const why = (e) =>
  e?.data?.reason ??
  String(e?.message ?? e)
    .split('\n')[0]
    .slice(0, 120)
const tryCall = (p) => p.catch((e) => ({ ok: false, reason: `error: ${why(e)}` }))
async function boundClient(who, opts = {}) {
  const c = new ConvexHttpClient(CONVEX_URL)
  const token = await mint(keys, { person: who })
  c.setAuth(token)
  const claimed = await tryCall(c.mutation(api.spike.claim, { token, ...opts }))
  return { c, claimed }
}
const who = person()
const { c: client, claimed } = await boundClient(who)
report.callerClaim = { changed: claimed.changed, version: claimed.version }
const ctxA = Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString('base64url')
const ctxB = Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString('base64url')
const step = (opts = {}) => mint(keys, { kind: 'step', person: who, ...opts, claims: { ctx: ctxA, ...opts.claims } })
const redeem = (c, token, op = 'unlock', ctx = ctxA) => tryCall(c.mutation(api.spike.verifyStep, { token, op, ctx }))
const s1 = await step()
const t = now()
report.verifyStep = {
  valid: await redeem(client, s1),
  replay: await redeem(client, s1),
  otherOp: await redeem(client, await step(), 'send'),
  ctxMismatch: await redeem(client, await step(), 'unlock', ctxB),
  otherSignIn: await redeem(client, await step({ person: person() })),
  sessionTokenAsStep: await redeem(client, await mint(keys, { person: who })),
  signedWithSessionKey: await redeem(client, await step({ key: 'session', header: { kid: keys.step.kid } })),
  typJWT: await redeem(client, await step({ header: { typ: 'JWT' } })),
  kidAbsent: await redeem(client, await step({ header: { kid: undefined } })),
  audArray: await redeem(client, await step({ claims: { aud: ['x', STEP_AUD] } })),
  issTrailingSlash: await redeem(client, await step({ claims: { iss: `${SITE_URL}/` } })),
  longLived1h: await redeem(client, await step({ claims: { iat: t, exp: t + 3600 } })),
  lifetime61s: await redeem(client, await step({ claims: { iat: t, exp: t + 61 } })),
  missingIat: await redeem(client, await step({ claims: { iat: undefined } })),
  missingExp: await redeem(client, await step({ claims: { exp: undefined } })),
  futureIat30s: await redeem(client, await step({ claims: { iat: t + 30, exp: t + 90 } })),
  futureIat4s: await redeem(client, await step({ claims: { iat: now() + 4, exp: now() + 64 } })),
  expired4s: await redeem(client, await step({ claims: { iat: now() - 64, exp: now() - 4 } })),
  expired7s: await redeem(client, await step({ claims: { iat: now() - 67, exp: now() - 7 } })),
  expired45s: await redeem(client, await step({ claims: { iat: t - 105, exp: t - 45 } })),
  jtiAbsent: await redeem(client, await step({ claims: { jti: undefined } })),
  jtiNumber: await redeem(client, await step({ claims: { jti: 1234567890123456 } })),
  jtiShort: await redeem(client, await step({ claims: { jti: 'abc' } })),
  genMismatch: await redeem(client, await step({ claims: { gen: 2 } })),
  repMismatch: await redeem(client, await step({ claims: { rep: 2 } })),
}
// Callers: none, authenticated but never claimed, another sign-in, and a lease that has ended.
const anon = new ConvexHttpClient(CONVEX_URL)
const unclaimed = new ConvexHttpClient(CONVEX_URL)
unclaimed.setAuth(await mint(keys, { person: who }))
const other = await boundClient(person())
const ended = person()
const endedClient = await boundClient(ended, { leaseMs: 1000 })
await new Promise((r) => setTimeout(r, 3000))
report.verifyStepCallers = {
  absentCaller: await redeem(anon, await step()),
  unclaimedBearerSameSignIn: await redeem(unclaimed, await step()),
  callerOfAnotherSignIn: await redeem(other.c, await step()),
  leaseEnded: await redeem(endedClient.c, await mint(keys, { kind: 'step', person: ended, claims: { ctx: ctxA } })),
}
// Atomic redemption: one token, eight concurrent calls.
const s2 = await step()
const racing = await Promise.all(Array.from({ length: 8 }, () => redeem(client, s2)))
report.verifyStepConcurrent = {
  calls: racing.length,
  ok: racing.filter((r) => r.ok).length,
  reasons: [...new Set(racing.filter((r) => !r.ok).map((r) => r.reason))],
}

// claim's strict session check on its own (verifySession runs it without a caller).
const vs = async (opts) =>
  tryCall(anon.mutation(api.spike.verifySession, { token: await mint(keys, { person: who, ...opts }) }))
report.verifySession = {
  valid: await vs({}),
  typJWT: await vs({ header: { typ: 'JWT' } }),
  typAbsent: await vs({ header: { typ: undefined } }),
  typStep: await vs({ header: { typ: STEP_TYP } }),
  kidAbsent: await vs({ header: { kid: undefined } }),
  audArray: await vs({ claims: { aud: ['x', 'trioditis:messages'] } }),
  issTrailingSlash: await vs({ claims: { iss: `${SITE_URL}/` } }),
  iatAbsent: await vs({ claims: { iat: undefined } }),
  lifetime121s: await vs({ claims: { iat: t, exp: t + 121 } }),
  lifetime1y: await vs({ claims: { iat: t, exp: t + 365 * 86400 } }),
  iatFuture30s: await vs({ claims: { iat: t + 30, exp: t + 150 } }),
  iatOld300: await vs({ claims: { iat: t - 300, exp: t + 60 } }),
  tidAbsent: await vs({ claims: { tid: undefined } }),
  tidNotJti: await vs({ claims: { tid: 'AAAAAAAAAAAAAAAAAAAAAA' } }),
  jtiShort: await vs({ claims: { jti: 'abc' } }),
  roleUnknown: await vs({ claims: { role: 'root' } }),
  genString: await vs({ claims: { gen: '3' } }),
}
// What must hold, checked here so a regression fails the run (the leeway figures above stay
// observations: they're timing at the edge of Convex's window).
// Every case named here must be present with an explicit boolean verdict: true only for the
// accepted ones listed, false for every other (a missing case or verdict fails too).
const expected = {
  verifyStep: {
    accepted: ['valid', 'futureIat4s', 'expired4s'],
    refused: [
      'replay',
      'otherOp',
      'ctxMismatch',
      'otherSignIn',
      'sessionTokenAsStep',
      'signedWithSessionKey',
      'typJWT',
      'kidAbsent',
      'audArray',
      'issTrailingSlash',
      'longLived1h',
      'lifetime61s',
      'missingIat',
      'missingExp',
      'futureIat30s',
      'expired7s',
      'expired45s',
      'jtiAbsent',
      'jtiNumber',
      'jtiShort',
      'genMismatch',
      'repMismatch',
    ],
  },
  verifyStepCallers: {
    accepted: [],
    refused: ['absentCaller', 'unclaimedBearerSameSignIn', 'callerOfAnotherSignIn', 'leaseEnded'],
  },
  verifySession: {
    accepted: ['valid'],
    refused: [
      'typJWT',
      'typAbsent',
      'typStep',
      'kidAbsent',
      'audArray',
      'issTrailingSlash',
      'iatAbsent',
      'lifetime121s',
      'lifetime1y',
      'iatFuture30s',
      'iatOld300',
      'tidAbsent',
      'tidNotJti',
      'jtiShort',
      'roleUnknown',
      'genString',
    ],
  },
}
const failures = []
for (const [section, { accepted, refused }] of Object.entries(expected)) {
  const got = report[section] ?? {}
  const names = [...accepted, ...refused]
  for (const extra of Object.keys(got).filter((k) => !names.includes(k)))
    failures.push(`${section}.${extra}: not expected`)
  for (const name of names) {
    const ok = got[name]?.ok
    if (typeof ok !== 'boolean') failures.push(`${section}.${name}: no verdict`)
    else if (ok !== accepted.includes(name)) failures.push(`${section}.${name}: ${ok ? 'accepted' : 'refused'}`)
  }
}
if (report.verifyStepConcurrent.ok !== 1)
  failures.push(`verifyStepConcurrent: ${report.verifyStepConcurrent.ok} of 8 succeeded`)
if (!claimed.changed) failures.push("the caller's own claim failed")
report.failures = failures
writeFileSync(join(import.meta.dirname, 'results/spike1b.json'), `${JSON.stringify(report, null, 2)}\n`)
if (failures.length) console.error(`spike1b: ${failures.length} failed\n${failures.join('\n')}`)
process.exit(failures.length ? 1 : 0)
