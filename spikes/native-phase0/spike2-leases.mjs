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
/** Authenticates c as who with 120 s tokens; resolves to a getter for the newest token. */
async function authed(c, who) {
  let last
  await new Promise((resolve) =>
    c.setAuth(
      async () => (last = await mint(keys, { person: who })),
      (ok) => ok && resolve(),
    ),
  )
  return () => last
}

// A. Refresh: 120 s tokens, the client's own schedule, a claim after every refresh, ~5 minutes.
if (which === 'refresh' || which === 'all') {
  const who = person()
  const c = client()
  const events = []
  const t0 = Date.now()
  const at = () => Math.round((Date.now() - t0) / 1000)
  let fetches = 0
  await new Promise((resolve) =>
    c.setAuth(
      async ({ forceRefreshToken }) => {
        fetches++
        events.push({ t: at(), event: 'fetchToken', forceRefreshToken })
        const token = await mint(keys, { person: who })
        // ADR §2: claim after every refresh (after the client has sent the new token).
        setTimeout(
          () =>
            c.mutation(api.spike.claim, { token, run: 'refresh' }).then(
              (r) => events.push({ t: at(), event: 'claim', version: r.version, changed: r.changed }),
              (e) => events.push({ t: at(), event: 'claim failed', e: String(e.message).slice(-60) }),
            ),
          1000,
        )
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
  c.onUpdate(api.spike.viewer, {}, (v) => viewer.push({ t: at(), state: v.state, version: v.version }))
  c.onUpdate(api.spike.counter, { name: `refresh-${who.sid}` }, (v) => counts.push({ t: at(), v }))
  const writer = new ConvexHttpClient(CONVEX_URL)
  const minutes = Number(process.env.REFRESH_SECONDS ?? 330)
  for (let s = 0; s < minutes; s += 15) {
    await sleep(15_000)
    writer.setAuth(await mint(keys, { person: who }))
    await writer
      .mutation(api.spike.bump, { name: `refresh-${who.sid}` })
      .catch((e) => events.push({ t: at(), event: 'bump failed', e: String(e.message).slice(0, 80) }))
  }
  await c.close()
  report.refresh = {
    seconds: at(),
    tokenFetches: fetches,
    events,
    viewerStates: [...new Set(viewer.map((v) => v.state))],
    viewerTimeline: viewer,
    reconnects: reconnects,
    viewerUpdates: viewer.length,
    counterUpdates: counts.length,
    counterLast: counts.at(-1),
    signedOutSeen: viewer.some((v) => v.state !== 'signed-in'),
  }
  save()
}

// B. Lag: one lease at a time, 3 s long, a live viewer query on it; when does it flip?
async function trial(run, leaseMs, expireAt) {
  const who = person()
  const c = client()
  const token = await authed(c, who)
  const flipped = new Promise((resolve) => {
    let seenIn = false
    c.onUpdate(api.spike.viewer, {}, (v) => {
      if (v.state === 'signed-in') seenIn = true
      else if (seenIn && v.state === 'signed-out') resolve(Date.now())
    })
  })
  const ms = expireAt ? expireAt - Date.now() : leaseMs
  const { expiresAt } = await c.mutation(api.spike.claim, { token: token(), leaseMs: ms, run })
  const seenAt = await Promise.race([flipped, sleep(60_000).then(() => null)])
  await c.close()
  return { sid: who.sid, expiresAt, seenAt }
}
async function lagReport(run, trials) {
  const http = new ConvexHttpClient(CONVEX_URL)
  const log = await http.query(api.spike.expiryLog, { run })
  const bySid = new Map(log.map((l) => [l.sid, l]))
  const total = []
  const scheduler = []
  const propagation = []
  for (const t of trials) {
    const l = bySid.get(t.sid)
    if (!t.seenAt || !l) continue
    total.push(t.seenAt - t.expiresAt)
    scheduler.push(l.ranAt - l.expiresAt)
    propagation.push(t.seenAt - l.ranAt)
  }
  return {
    missed: trials.filter((t) => !t.seenAt).length,
    totalMs: stats(total),
    schedulerMs: stats(scheduler),
    runToClientMs: stats(propagation),
  }
}
if (which === 'lag' || which === 'all') {
  const run = `lag-${Date.now()}`
  const trials = []
  for (let i = 0; i < 30; i++) trials.push(await trial(run, 3000))
  await sleep(1000)
  report.lagSequential = await lagReport(run, trials)
  save()
}

// C. Burst: 100 sign-ins whose leases all end at the same moment, each with a live query.
if (which === 'burst' || which === 'all') {
  const run = `burst-${Date.now()}`
  const expireAt = Date.now() + 15_000
  const trials = await Promise.all(Array.from({ length: 100 }, () => trial(run, 0, expireAt)))
  await sleep(1000)
  report.lagBurst100 = await lagReport(run, trials)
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
  const tokenExpiresInS = exp - Date.now() / 1000
  for (let i = 0; i < 9 && !close; i++) {
    await sleep(10_000)
    await keep()
  }
  ws.close()
  report.staleToken = { tokenExpiresAtS: Math.round(tokenExpiresInS), events: seen, close }
  save()
}
process.exit(0)
