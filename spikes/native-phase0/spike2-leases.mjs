// Spike 2 (ADR 0016 phase 0): does an open subscription survive a token refresh, how long after
// a lease's expiresAt does its scheduled deletion re-run a live query to signed-out, and what
// does the pinned Convex do with a websocket whose token expires and is never refreshed?
// Usage: node spike2-leases.mjs [refresh|lag|burst|stale|all]
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { ConvexClient, ConvexHttpClient } from 'convex/browser'
import { anyApi as api } from 'convex/server'
import { CONVEX_URL, sleep } from './lib/convex.mjs'
import { loadKeys, mint, person } from './lib/tokens.mjs'

const out = process.env.SPIKE2_OUT ?? join(import.meta.dirname, 'results/spike2.json')
mkdirSync(join(import.meta.dirname, 'results'), { recursive: true })
let report = {}
try {
  report = JSON.parse(readFileSync(out, 'utf8'))
} catch {}
const save = () => writeFileSync(out, `${JSON.stringify(report, null, 2)}\n`)
const keys = await loadKeys(process.env.M0SPK_KEYS ?? join(import.meta.dirname, '.state/keys.json'))
const which = process.argv[2] ?? 'all'
if (!['refresh', 'lag', 'burst', 'stale', 'all'].includes(which)) {
  console.error(`spike2: unknown mode ${which} (refresh, lag, burst, stale or all)`)
  process.exit(2)
}
// What must hold (timings stay observations): a regression fails the run.
const failures = []
const stats = (xs) => {
  const s = [...xs].sort((a, b) => a - b)
  const q = (p) => s[Math.min(s.length - 1, Math.floor(p * s.length))]
  return {
    n: s.length,
    min: s[0],
    p50: q(0.5),
    p90: q(0.9),
    max: s[s.length - 1],
    mean: Math.round(s.reduce((a, b) => a + b, 0) / s.length),
  }
}
const client = () => new ConvexClient(CONVEX_URL, { unsavedChangesWarning: false })
// A. Refresh: 120 s tokens on the client's own schedule, each claimed (over HTTP, the token as its
// own bearer) before the client gets it, ~5.5 minutes; then wait past every lease version's
// deadline and read the expiry jobs' own records: every superseded version's job must have run
// and deleted nothing, and the last version's job must have deleted the lease.
if (which === 'refresh' || which === 'all') {
  const who = person()
  const run = `refresh-${Date.now()}`
  const c = client()
  const events = []
  const claims = []
  const t0 = Date.now()
  const at = () => Math.round((Date.now() - t0) / 1000)
  let fetches = 0
  let last
  await new Promise((resolve) =>
    c.setAuth(
      async ({ forceRefreshToken }) => {
        fetches++
        events.push({ t: at(), event: 'fetchToken', forceRefreshToken })
        const token = await mint(keys, { person: who })
        const h = new ConvexHttpClient(CONVEX_URL)
        h.setAuth(token)
        try {
          const r = await h.mutation(api.spike.claim, { token, run })
          claims.push(r)
          events.push({ t: at(), event: 'claim', version: r.version, changed: r.changed })
        } catch (e) {
          events.push({ t: at(), event: 'claim failed', e: String(e?.data?.reason ?? e.message).slice(0, 80) })
        }
        last = token
        return token
      },
      (ok) => {
        events.push({ t: at(), event: 'onChange', ok })
        if (ok) resolve()
      },
    ),
  )
  const viewer = []
  const counts = []
  // The client logs its websocket reconnects; count them.
  let reconnects = 0
  const log = console.log
  console.log = (...a) => {
    if (String(a[0]).includes('reconnect')) reconnects++
    log(...a)
  }
  c.onUpdate(api.spike.viewer, {}, (v) =>
    viewer.push({ t: at(), state: v.state, version: v.version, reason: v.reason }),
  )
  c.onUpdate(api.spike.counter, { name: `refresh-${who.sid}` }, (v) => counts.push({ t: at(), v }))
  // Bumps from another connection, with the newest (claimed) token.
  const writer = new ConvexHttpClient(CONVEX_URL)
  const seconds = Number(process.env.REFRESH_SECONDS ?? 330)
  let bumps = 0
  for (let s = 0; s < seconds; s += 15) {
    await sleep(15_000)
    writer.setAuth(last)
    await writer.mutation(api.spike.bump, { name: `refresh-${who.sid}` }).then(
      () => bumps++,
      (e) => events.push({ t: at(), event: 'bump failed', e: String(e?.data?.reason ?? e.message).slice(0, 80) }),
    )
  }
  await c.close()
  const closedAt = at()
  // Every version's job runs at its expiresAt: wait for the newest one, plus margin.
  const lastDeadline = Math.max(...claims.map((r) => r.expiresAt))
  await sleep(Math.max(0, lastDeadline - Date.now()) + 5_000)
  const records = await new ConvexHttpClient(CONVEX_URL).query(api.spike.expiryLog, { run })
  const versions = claims.filter((r) => r.changed).map((r) => r.version)
  const newest = Math.max(...versions)
  const byVersion = new Map(records.map((r) => [r.version, r]))
  const problems = []
  for (const v of versions) {
    const r = byVersion.get(v)
    if (!r) problems.push(`version ${v}: no job record`)
    else if (v < newest && r.deleted) problems.push(`version ${v} (superseded) deleted the lease`)
    else if (v === newest && !r.deleted) problems.push(`version ${v} (newest) did not delete the lease`)
  }
  if (records.length !== versions.length) problems.push(`${records.length} records for ${versions.length} versions`)
  const firstIn = viewer.findIndex((v) => v.state === 'signed-in')
  report.refresh = {
    run,
    seconds: closedAt,
    waitedForJobsUntilS: at(),
    tokenFetches: fetches,
    events,
    viewerStates: [...new Set(viewer.map((v) => v.state))],
    viewerTimeline: viewer,
    signedOutAfterFirstSignedIn: firstIn >= 0 && viewer.slice(firstIn).some((v) => v.state !== 'signed-in'),
    reconnects,
    bumps,
    counterUpdates: counts.length,
    counterLast: counts.at(-1),
    expiryJobs: records
      .sort((x, y) => x.version - y.version)
      .map((r) => ({
        version: r.version,
        expiresAtS: Math.round((r.expiresAt - t0) / 1000),
        ranLateMs: r.ranAt - r.expiresAt,
        deleted: r.deleted,
        currentVersion: r.currentVersion ?? null,
      })),
    problems,
    passed: problems.length === 0,
  }
  const refreshFailures = [...problems]
  if (reconnects !== 0) refreshFailures.push(`${reconnects} reconnects`)
  // Every token fetched was claimed, it refreshed at least once, and the viewer was only ever
  // signed in (a run that never signed in, or whose claims failed, fails here).
  const claimFailures = events.filter((e) => e.event === 'claim failed').length
  if (claimFailures) refreshFailures.push(`${claimFailures} claims failed`)
  if (claims.length !== fetches) refreshFailures.push(`${claims.length} claims for ${fetches} token fetches`)
  if (versions.length < 2) refreshFailures.push(`${versions.length} lease versions (no refresh seen)`)
  if (!viewer.length || viewer.some((v) => v.state !== 'signed-in'))
    refreshFailures.push(`viewer states ${[...new Set(viewer.map((v) => v.state))].join(', ') || 'none'}`)
  report.refresh.failures = refreshFailures
  report.refresh.passed = refreshFailures.length === 0
  for (const f of refreshFailures) failures.push(`refresh: ${f}`)
  save()
}

// B. Lag: one lease at a time, 3 s long, a live viewer query on it; when does it flip? Each token
// is claimed before the client gets it (as the real client does), with the spike's short lease.
async function trial(run, leaseMs, expireAt) {
  const who = person()
  const c = client()
  await new Promise((resolve) =>
    c.setAuth(
      async () => {
        const token = await mint(keys, { person: who })
        const h = new ConvexHttpClient(CONVEX_URL)
        h.setAuth(token)
        await h.mutation(api.spike.claim, { token, leaseMs: expireAt ? expireAt - Date.now() : leaseMs, run })
        return token
      },
      (ok) => ok && resolve(),
    ),
  )
  const flipped = new Promise((resolve) => {
    let seenIn = false
    c.onUpdate(api.spike.viewer, {}, (v) => {
      if (v.state === 'signed-in') seenIn = true
      else if (seenIn && v.state === 'signed-out') resolve(Date.now())
    })
  })
  const seenAt = await Promise.race([flipped, sleep(60_000).then(() => null)])
  await c.close()
  return { sid: who.sid, seenAt }
}
async function lagReport(run, trials) {
  const http = new ConvexHttpClient(CONVEX_URL)
  const log = await http.query(api.spike.expiryLog, { run })
  // The job that deleted each sign-in's lease (superseded versions' jobs delete nothing).
  const bySid = new Map(log.filter((l) => l.deleted).map((l) => [l.sid, l]))
  const total = []
  const scheduler = []
  const propagation = []
  for (const t of trials) {
    const l = bySid.get(t.sid)
    if (!t.seenAt || !l) continue
    total.push(t.seenAt - l.expiresAt)
    scheduler.push(l.ranAt - l.expiresAt)
    propagation.push(t.seenAt - l.ranAt)
  }
  return {
    missed: trials.filter((t) => !t.seenAt || !bySid.get(t.sid)).length,
    jobs: log.length,
    deletingJobs: bySid.size,
    totalMs: stats(total),
    schedulerMs: stats(scheduler),
    runToClientMs: stats(propagation),
    // Per trial, in order: [total, scheduler, run-to-client] ms.
    raw: total.map((x, i) => [x, scheduler[i], propagation[i]]),
  }
}
// Every trial's lease deleted by its own job and seen signed-out by its live query.
function lagHolds(name, r, n) {
  if (r.missed !== 0) failures.push(`${name}: ${r.missed} of ${n} never seen signed-out`)
  if (r.deletingJobs !== n) failures.push(`${name}: ${r.deletingJobs} deleting jobs for ${n} trials`)
}
if (which === 'lag' || which === 'all') {
  const run = `lag-${Date.now()}`
  const trials = []
  for (let i = 0; i < 30; i++) trials.push(await trial(run, 3000))
  await sleep(1000)
  report.lagSequential = await lagReport(run, trials)
  lagHolds('lag', report.lagSequential, trials.length)
  save()
}

// C. Burst: 100 sign-ins whose leases all end at the same moment, each with a live query.
if (which === 'burst' || which === 'all') {
  const run = `burst-${Date.now()}`
  const expireAt = Date.now() + 15_000
  const trials = await Promise.all(Array.from({ length: 100 }, () => trial(run, 0, expireAt)))
  await sleep(1000)
  report.lagBurst100 = await lagReport(run, trials)
  lagHolds('burst', report.lagBurst100, trials.length)
  save()
}

// D. A raw sync client that authenticates once with a 20 s token and never refreshes (a stolen
// token, or a client that ignores its schedule). Its lease is kept alive by the real sign-in;
// the lease row changes every 10 s, so the query keeps re-running. Does the server stop it?
if (which === 'stale' || which === 'all') {
  const who = person()
  const keeper = new ConvexHttpClient(CONVEX_URL)
  const keep = async () => {
    const token = await mint(keys, { person: who })
    keeper.setAuth(token)
    return keeper.mutation(api.spike.claim, { token, leaseMs: 300_000, run: 'stale' })
  }
  await keep()
  const exp = Math.floor(Date.now() / 1000) + 20
  const token = await mint(keys, { person: who, claims: { iat: exp - 120, exp } })
  // Bound like any client's token: claimed over HTTP with itself as the bearer (an older iat, so
  // it is registered without moving the lease the keeper keeps alive).
  const staleHttp = new ConvexHttpClient(CONVEX_URL)
  staleHttp.setAuth(token)
  const staleClaim = await staleHttp.mutation(api.spike.claim, { token, run: 'stale' })
  const ws = new WebSocket(`${CONVEX_URL.replace('http', 'ws')}/api/1.50.0/sync`)
  const t0 = Date.now()
  const at = () => Math.round((Date.now() - t0) / 100) / 10
  const seen = []
  let close = null
  ws.onmessage = (m) => {
    const msg = JSON.parse(m.data)
    if (msg.type === 'Transition') {
      for (const mod of msg.modifications ?? [])
        seen.push({ t: at(), type: mod.type, value: mod.value?.state ?? mod.errorMessage?.slice(0, 80) })
    } else if (msg.type !== 'Ping') seen.push({ t: at(), type: msg.type, error: msg.error?.slice?.(0, 120) })
  }
  ws.onclose = (e) => {
    close = { t: at(), code: e.code, reason: e.reason?.slice(0, 120) }
  }
  await new Promise((r) => (ws.onopen = r))
  ws.send(
    JSON.stringify({
      type: 'Connect',
      sessionId: crypto.randomUUID(),
      connectionCount: 0,
      lastCloseReason: null,
      clientTs: Date.now(),
    }),
  )
  ws.send(JSON.stringify({ type: 'Authenticate', baseVersion: 0, tokenType: 'User', value: token }))
  ws.send(
    JSON.stringify({
      type: 'ModifyQuerySet',
      baseVersion: 0,
      newVersion: 1,
      modifications: [{ type: 'Add', queryId: 0, udfPath: 'spike:viewer', args: [{}] }],
    }),
  )
  // When the token expires, in seconds after t0 (the same clock the close is timed by).
  const tokenExpiresInS = exp - t0 / 1000
  for (let i = 0; i < 9 && !close; i++) {
    await sleep(10_000)
    await keep()
  }
  ws.close()
  report.staleToken = {
    tokenExpiresAtS: Math.round(tokenExpiresInS),
    staleClaimChanged: staleClaim.changed,
    events: seen,
    close,
  }
  // The socket was authenticated (the viewer answered signed-in) and closed by the server no
  // earlier than the token's expiry: a refusal or protocol error closing it sooner fails.
  if (!seen.some((e) => e.type === 'QueryUpdated' && e.value === 'signed-in'))
    failures.push('stale: the socket never answered signed-in')
  if (!close) failures.push('stale: the server never closed the socket of an expired token')
  else if (close.t < tokenExpiresInS)
    failures.push(`stale: closed at ${close.t} s, before the token expired at ${tokenExpiresInS.toFixed(1)} s`)
  save()
}
if (failures.length) console.error(`spike2: ${failures.length} failed\n${failures.join('\n')}`)
process.exit(failures.length ? 1 : 0)
