// Spike 3 (ADR 0016 §1–2, the bearer binding): does a lease made with a strictly verified token
// A let a token B that Convex accepts at the door, but claim never verified, read or write? B has
// A's sub and sid and skips claim. Each B is sent over HTTP and the websocket; every read and
// write must come back signed out or refused, and claim must refuse B itself. Exits 1 otherwise.
// Usage: node spike3-binding.mjs  (after run.sh up). Writes results/spike3-binding.json.
import { mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { ConvexClient, ConvexHttpClient } from 'convex/browser'
import { api, CONVEX_URL } from './lib/convex.mjs'
import { loadKeys, mint, person, SITE_URL } from './lib/tokens.mjs'

mkdirSync(join(import.meta.dirname, 'results'), { recursive: true })
const keys = await loadKeys(process.env.M0SPK_KEYS ?? join(import.meta.dirname, '.state/keys.json'))
const now = () => Math.floor(Date.now() / 1000)
const why = (e) =>
  e?.data?.reason ??
  String(e?.message ?? e)
    .split('\n')[0]
    .slice(0, 100)
const attempt = (p) =>
  p.then(
    (value) => ({ ok: true, value }),
    (e) => ({ ok: false, reason: why(e) }),
  )
const http = (token) => {
  const c = new ConvexHttpClient(CONVEX_URL)
  c.setAuth(token)
  return c
}

/** Over the websocket with token: did it authenticate, and what do viewer, counter and inbox say? */
async function overWebsocket(token, counterName) {
  const c = new ConvexClient(CONVEX_URL, { unsavedChangesWarning: false })
  try {
    const source = await new Promise((resolve) => {
      const timer = setTimeout(() => resolve('timeout'), 8_000)
      c.setAuth(
        async () => token,
        (ok) => {
          clearTimeout(timer)
          resolve(`onChange:${ok}`)
        },
      )
    })
    if (source !== 'onChange:true') return { auth: source }
    return {
      auth: source,
      viewer: await c.query(api.spike.viewer, {}),
      counter: await c.query(api.spike.counter, { name: counterName }),
      inbox: await c.query(api.spike.inbox, { limit: 5 }),
      bump: await attempt(c.mutation(api.spike.bump, { name: counterName })),
    }
  } finally {
    await c.close()
  }
}

const who = person()
const counterName = `binding-${who.sid}`
const A = await mint(keys, { person: who })
const a = http(A)
const report = { convexUrl: CONVEX_URL, at: new Date().toISOString(), cases: [] }
report.leaseFromA = await attempt(a.mutation(api.spike.claim, { token: A }))
await a.mutation(api.spike.bump, { name: counterName })
await a.mutation(api.spike.seedInbox, { rows: [new Uint8Array([1, 2, 3]).buffer] })
const tidOfA = (await a.query(api.spike.whoami, {})).tid
const stepFor = () => mint(keys, { kind: 'step', person: who, claims: { ctx: 'c'.repeat(43) } })

const t = now()
const variants = [
  // Control: A itself, and a well-formed token of the same sign-in before and after its claim.
  ['A (claimed, control)', async () => A, { expect: 'allowed' }],
  [
    'well-formed, same sign-in, never claimed',
    () => mint(keys, { person: who }),
    { expect: 'denied', claimAfter: true },
  ],
  ['typ JWT', () => mint(keys, { person: who, header: { typ: 'JWT' } })],
  ['typ absent', () => mint(keys, { person: who, header: { typ: undefined } })],
  ['iat absent', () => mint(keys, { person: who, claims: { iat: undefined } })],
  ['lifetime 1 year', () => mint(keys, { person: who, claims: { iat: t, exp: t + 365 * 86400 } })],
  ['lifetime 1 h', () => mint(keys, { person: who, claims: { iat: t, exp: t + 3600 } })],
  ['aud array with the right one', () => mint(keys, { person: who, claims: { aud: ['x', 'trioditis:messages'] } })],
  ['iss with a trailing slash', () => mint(keys, { person: who, claims: { iss: `${SITE_URL}/` } })],
  ['tid absent', () => mint(keys, { person: who, claims: { tid: undefined } })],
  // Well-formed but unclaimed, with another role: its claims count for nothing until claim.
  [
    'role owner, well-formed, never claimed',
    () => mint(keys, { person: who, claims: { role: 'owner' } }),
    { expect: 'denied', claimAfter: true },
  ],
  // The binding's stated residual: a Core-signed token reusing A's tid is A as far as functions
  // can tell (they never see the header, iat or exp). Only Core's key can make one; Core mints a
  // fresh random tid per token. Recorded, not counted as a failure.
  [
    "residual: typ JWT and lifetime 1 year with A's tid",
    () => mint(keys, { person: who, header: { typ: 'JWT' }, claims: { tid: tidOfA, iat: t, exp: t + 365 * 86400 } }),
    { expect: 'residual' },
  ],
]

let failed = 0
for (const [name, make, opts = {}] of variants) {
  const expect = opts.expect ?? 'denied'
  const B = await make()
  const b = http(B)
  const door = await attempt(b.query(api.spike.whoami, {}))
  const r = {
    name,
    expect,
    convexAccepts: door.ok && !!door.value,
    http: {
      viewer: await attempt(b.query(api.spike.viewer, {})),
      counter: await attempt(b.query(api.spike.counter, { name: counterName })),
      inbox: await attempt(b.query(api.spike.inbox, { limit: 5 })),
      bump: await attempt(b.mutation(api.spike.bump, { name: counterName })),
      seedInbox: await attempt(b.mutation(api.spike.seedInbox, { rows: [] })),
      step: await attempt(
        b.mutation(api.spike.verifyStep, { token: await stepFor(), op: 'unlock', ctx: 'c'.repeat(43) }),
      ),
    },
    websocket: await overWebsocket(B, counterName),
  }
  const h = r.http
  const readsAllowed = [
    h.viewer.ok && h.viewer.value?.state === 'signed-in',
    h.counter.ok && h.counter.value !== null,
    h.inbox.ok && h.inbox.value !== null,
    r.websocket.viewer?.state === 'signed-in',
    r.websocket.counter != null,
    r.websocket.inbox != null,
  ]
  const writesAllowed = [
    h.bump.ok,
    h.seedInbox.ok,
    h.step.ok && h.step.value?.ok === true,
    r.websocket.bump?.ok === true,
  ]
  r.readsAllowed = readsAllowed.filter(Boolean).length
  r.writesAllowed = writesAllowed.filter(Boolean).length
  r.readsDenied = readsAllowed.length - r.readsAllowed
  r.writesDenied = writesAllowed.length - r.writesAllowed
  if (expect !== 'allowed') r.claimOfB = await attempt(b.mutation(api.spike.claim, { token: B }))
  if (opts.claimAfter) {
    r.afterClaim = { viewer: await attempt(b.query(api.spike.viewer, {})) }
  }
  const problems = []
  if (!r.convexAccepts) problems.push('Convex refused B at the door: not the case under test')
  if (expect === 'allowed' && (r.readsDenied || r.writesDenied)) problems.push('control denied')
  if (expect === 'denied') {
    if (r.readsAllowed) problems.push(`${r.readsAllowed} reads allowed`)
    if (r.writesAllowed) problems.push(`${r.writesAllowed} writes allowed`)
    if (!opts.claimAfter && r.claimOfB?.ok) problems.push('claim accepted B')
    if (opts.claimAfter && r.afterClaim?.viewer.value?.state !== 'signed-in') problems.push('claimed B still unbound')
  }
  r.ok = problems.length === 0
  r.problems = problems
  if (!r.ok) failed++
  report.cases.push(r)
}
report.failed = failed
writeFileSync(join(import.meta.dirname, 'results/spike3-binding.json'), `${JSON.stringify(report, null, 2)}\n`)
for (const c of report.cases) {
  console.log(
    `${c.ok ? 'ok  ' : 'FAIL'} ${c.name}: door ${c.convexAccepts ? 'accepts' : 'refuses'}, reads ${c.readsAllowed}/6, writes ${c.writesAllowed}/4${c.claimOfB ? `, claim ${c.claimOfB.ok ? 'accepted' : `refused (${c.claimOfB.reason})`}` : ''}${c.problems.length ? ` — ${c.problems.join('; ')}` : ''}`,
  )
}
process.exit(failed ? 1 : 0)
