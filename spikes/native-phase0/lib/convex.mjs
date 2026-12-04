import { ConvexClient, ConvexHttpClient } from 'convex/browser'
import { anyApi } from 'convex/server'

export const api = anyApi
export const CONVEX_URL = process.env.CONVEX_URL ?? 'http://127.0.0.1:3320'

/** One authenticated HTTP query: { ok, value } or { ok: false, error }. */
export async function httpQuery(token, fn = api.spike.whoami, args = {}, url = CONVEX_URL) {
  const client = new ConvexHttpClient(url)
  if (token !== null) client.setAuth(token)
  try {
    return { ok: true, value: await client.query(fn, args) }
  } catch (error) {
    return {
      ok: false,
      error: String(error?.message ?? error)
        .split('\n')[0]
        .slice(0, 160),
    }
  }
}

/**
 * Authenticate over the websocket and report how it ended, without guessing: every fetchToken
 * call and onChange callback with its time (ms since start), and the completion source:
 * 'onChange:true', 'onChange:false' or 'timeout' (no callback within timeoutMs). After
 * onChange(true) it also runs whoami, so "accepted" means the server answered as that identity.
 */
export async function wsAuth(token, url = CONVEX_URL, timeoutMs = 6_000) {
  const client = new ConvexClient(url, { unsavedChangesWarning: false })
  const t0 = Date.now()
  const events = []
  try {
    const source = await new Promise((resolve) => {
      const timer = setTimeout(() => resolve('timeout'), timeoutMs)
      client.setAuth(
        async ({ forceRefreshToken }) => {
          events.push({ ms: Date.now() - t0, event: 'fetchToken', forceRefreshToken })
          return token
        },
        (ok) => {
          events.push({ ms: Date.now() - t0, event: 'onChange', ok })
          clearTimeout(timer)
          resolve(`onChange:${ok}`)
        },
      )
    })
    const elapsedMs = Date.now() - t0
    const identity = source === 'onChange:true' ? await client.query(api.spike.whoami, {}) : null
    return { source, elapsedMs, events, identity }
  } finally {
    await client.close()
  }
}

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
