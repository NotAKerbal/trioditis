// A minimal test issuer for the phase 0 spikes (ADR 0016 §1). Core's real minting is phase 1's;
// this only makes tokens of the shapes the ADR names, and broken ones, to see what the pinned
// Convex accepts. Private keys stay in .state/keys.json (mode 0600) and are never printed.
import { randomBytes } from 'node:crypto'
import { chmodSync, existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname } from 'node:path'
import { exportJWK, generateKeyPair, importJWK, SignJWT } from 'jose'

export const SITE_URL = process.env.SITE_URL ?? 'http://localhost:19180'
export const SESSION_AUD = 'trioditis:messages'
export const STEP_AUD = 'trioditis:messages:step'
export const SESSION_TYP = 'trioditis-messages+jwt'
export const STEP_TYP = 'trioditis-messages-step+jwt'

const b64url = (bytes) => Buffer.from(bytes).toString('base64url')

async function es256(kid) {
  const { privateKey, publicKey } = await generateKeyPair('ES256', { extractable: true })
  const priv = { ...(await exportJWK(privateKey)), kid, alg: 'ES256' }
  const pub = { ...(await exportJWK(publicKey)), kid, alg: 'ES256', use: 'sig' }
  return { kid, priv, pub }
}

/** session: the Messages token key; step: the step key; rogue: another key under the session kid. */
export async function loadKeys(path) {
  if (!existsSync(path)) {
    mkdirSync(dirname(path), { recursive: true, mode: 0o700 })
    const keys = {
      session: await es256(`m-${b64url(randomBytes(6))}`),
      session2: await es256(`m-${b64url(randomBytes(6))}`),
      step: await es256(`s-${b64url(randomBytes(6))}`),
      unknown: await es256(`u-${b64url(randomBytes(6))}`),
    }
    keys.rogue = { ...(await es256(keys.session.kid)) }
    writeFileSync(path, JSON.stringify(keys), { mode: 0o600 })
  }
  chmodSync(path, 0o600)
  return JSON.parse(readFileSync(path, 'utf8'))
}

/** The JWKS Messages trusts: the session key (and a second during a rotation). */
export function jwks(keys, names = ['session']) {
  return { keys: names.map((n) => keys[n].pub) }
}
export function jwksDataUri(keys, names) {
  const json = JSON.stringify(jwks(keys, names))
  return `data:application/json;base64,${Buffer.from(json).toString('base64')}`
}

export function person() {
  return {
    sub: `p_${b64url(randomBytes(9))}`,
    sid: b64url(randomBytes(16)).slice(0, 22),
  }
}

/**
 * A token. kind 'session' or 'step'. `key` picks the signing key; `header` and `claims` override
 * (a value of undefined deletes the field); `now` is seconds.
 */
export async function mint(keys, opts = {}) {
  const kind = opts.kind ?? 'session'
  const key = keys[opts.key ?? (kind === 'step' ? 'step' : 'session')]
  const now = opts.now ?? Math.floor(Date.now() / 1000)
  const who = opts.person ?? person()
  const life = kind === 'step' ? 60 : 120
  const claims = {
    iss: SITE_URL,
    aud: kind === 'step' ? STEP_AUD : SESSION_AUD,
    sub: who.sub,
    sid: who.sid,
    gen: 3,
    rep: 1,
    role: 'member',
    auth_time: now - 30,
    cred: [b64url(randomBytes(16)), b64url(randomBytes(16))],
    iat: now,
    exp: now + life,
    jti: b64url(randomBytes(16)),
    ...(kind === 'step' ? { op: 'unlock', ctx: b64url(randomBytes(32)) } : {}),
  }
  Object.assign(claims, opts.claims ?? {})
  // `tid` repeats the jti as a custom claim, the only kind Convex shows functions (ADR §1, the
  // bearer binding); it follows an overridden jti unless the case sets it itself.
  if (!('tid' in (opts.claims ?? {}))) claims.tid = claims.jti
  for (const [k, v] of Object.entries(claims)) if (v === undefined) delete claims[k]
  const header = { alg: 'ES256', typ: kind === 'step' ? STEP_TYP : SESSION_TYP, kid: key.kid }
  Object.assign(header, opts.header ?? {})
  for (const [k, v] of Object.entries(header)) if (v === undefined) delete header[k]
  const privateKey = await importJWK(key.priv, 'ES256')
  return new SignJWT(claims).setProtectedHeader(header).sign(privateKey)
}

/** A token with alg none (unsigned), to check Convex refuses it. */
export function unsigned(claims) {
  const enc = (o) => Buffer.from(JSON.stringify(o)).toString('base64url')
  return `${enc({ alg: 'none', typ: SESSION_TYP })}.${enc(claims)}.`
}
