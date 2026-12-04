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
 * Authenticate over the websocket: { auth: true | 'refused', identity }. The pinned backend answers
 * a token it refuses by closing the socket (auth_update_failed, close 1006), and the client then
 * reconnects with backoff and never reports false, so "not authenticated within timeoutMs" is
 * the refusal.
 */
export async function wsAuth(token, url = CONVEX_URL, timeoutMs = 6_000) {
  const client = new ConvexClient(url, { unsavedChangesWarning: false })
  try {
    const auth = await new Promise((resolve) => {
      const timer = setTimeout(() => resolve('refused'), timeoutMs)
      client.setAuth(
        async () => token,
        (ok) => {
          clearTimeout(timer)
          resolve(ok ? true : 'refused')
        },
      )
    })
    const identity = auth === true ? await client.query(api.spike.whoami, {}) : null
    return { auth, identity }
  } finally {
    await client.close()
  }
}

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
