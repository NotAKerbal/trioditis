// Spike 1, second part: the exact expiry and not-before leeway of the pinned Convex (HTTP path),
// and whether Messages' own code can verify tokens with jose inside a mutation (step tokens, and
// the session token's header and lifetime, which Convex leaves unchecked or unexposed).
import { mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { ConvexHttpClient } from 'convex/browser'
import { anyApi as api } from 'convex/server'
import { CONVEX_URL, httpQuery } from './lib/convex.mjs'
import { loadKeys, mint, person, STEP_TYP } from './lib/tokens.mjs'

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

// jose inside mutations.
const who = person()
const client = new ConvexHttpClient(CONVEX_URL)
client.setAuth(await mint(keys, { person: who }))
const step = (opts = {}) => mint(keys, { kind: 'step', person: who, ...opts })
const s1 = await step()
report.verifyStep = {
  valid: await client.mutation(api.spike.verifyStep, { token: s1, op: 'unlock' }),
  replay: await client.mutation(api.spike.verifyStep, { token: s1, op: 'unlock' }),
  otherOp: await client.mutation(api.spike.verifyStep, { token: await step(), op: 'send' }),
  otherSignIn: await client.mutation(api.spike.verifyStep, { token: await step({ person: person() }), op: 'unlock' }),
  sessionTokenAsStep: await client.mutation(api.spike.verifyStep, {
    token: await mint(keys, { person: who }),
    op: 'unlock',
  }),
  signedWithSessionKey: await client.mutation(api.spike.verifyStep, {
    token: await step({ key: 'session', header: { kid: keys.step.kid } }),
    op: 'unlock',
  }),
  typJWT: await client.mutation(api.spike.verifyStep, { token: await step({ header: { typ: 'JWT' } }), op: 'unlock' }),
  expired45s: await client.mutation(api.spike.verifyStep, {
    token: await step({ claims: { iat: now() - 105, exp: now() - 45 } }),
    op: 'unlock',
  }),
}
report.verifySession = {
  valid: await client.mutation(api.spike.verifySession, { token: await mint(keys, { person: who }) }),
  typJWT: await client.mutation(api.spike.verifySession, {
    token: await mint(keys, { person: who, header: { typ: 'JWT' } }),
  }),
  typStep: await client.mutation(api.spike.verifySession, {
    token: await mint(keys, { person: who, header: { typ: STEP_TYP } }),
  }),
  iatOld300: await client.mutation(api.spike.verifySession, {
    token: await mint(keys, { person: who, claims: { iat: now() - 300, exp: now() + 60 } }),
  }),
}
for (const k of Object.keys(report.verifySession)) {
  delete report.verifySession[k].iat
  delete report.verifySession[k].exp
}
writeFileSync(join(import.meta.dirname, 'results/spike1b.json'), `${JSON.stringify(report, null, 2)}\n`)
process.exit(0)
