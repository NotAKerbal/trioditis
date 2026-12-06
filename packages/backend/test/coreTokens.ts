import { exportJWK, generateKeyPair, SignJWT } from 'jose'
import { api } from '../convex/_generated/api'
import { SESSION_AUD, SESSION_TYP, STEP_AUD, STEP_TYP } from '../convex/lib/coreIdentity'
import type { T } from './setup'

// A stand-in for a household Core's Messages token minting (ADR 0016 of the v2 repository, §1),
// for tests: keys made here, tokens of the shapes Core makes, and broken ones.

// A test stack's Core: plain HTTP on loopback, as the m1a stack's is (the probes need one).
export const ISSUER = 'http://localhost:19980'

type Key = { kid: string; privateKey: CryptoKey; publicJwk: Record<string, unknown> }

async function es256(kid: string): Promise<Key> {
  const { privateKey, publicKey } = await generateKeyPair('ES256', { extractable: true })
  return { kid, privateKey, publicJwk: { ...(await exportJWK(publicKey)), kid, alg: 'ES256', use: 'sig' } }
}

export type Keys = { session: Key; step: Key; rogue: Key; other: Key }

export async function makeKeys(): Promise<Keys> {
  const session = await es256('m-session-1')
  return {
    session,
    step: await es256('s-step-1'),
    // Another key under the session key's kid, and one Core never published.
    rogue: await es256(session.kid),
    other: await es256('m-other-1'),
  }
}

const dataUri = (keys: Key[]) =>
  `data:application/json;base64,${btoa(JSON.stringify({ keys: keys.map((k) => k.publicJwk) }))}`

/** A Core-mode deployment's settings, as project.sh writes them. */
export function coreMode(keys: Keys, rep = 1) {
  process.env.TRIODITIS_IDENTITY = 'core'
  process.env.TRIODITIS_CORE_ISSUER = ISSUER
  process.env.TRIODITIS_CORE_JWKS = dataUri([keys.session])
  process.env.TRIODITIS_CORE_STEP_JWKS = dataUri([keys.step])
  process.env.TRIODITIS_RESTORE_EPOCH = String(rep)
  delete process.env.TRIODITIS_TEST_PROBES
  delete process.env.TRIODITIS_TEST_STACK
}

/** A test stack's probes (lib/coreIdentity.ts' probeOn): the list, and the stack's own marker. */
export function testProbes(list: string) {
  process.env.TRIODITIS_TEST_STACK = '1'
  process.env.TRIODITIS_TEST_PROBES = list
}

export function localMode() {
  delete process.env.TRIODITIS_IDENTITY
  process.env.TRIODITIS_CORE_ISSUER = 'https://core-identity-off.invalid'
  process.env.TRIODITIS_CORE_JWKS = 'data:application/json;base64,eyJrZXlzIjpbXX0='
  delete process.env.TRIODITIS_CORE_STEP_JWKS
  delete process.env.TRIODITIS_RESTORE_EPOCH
  delete process.env.TRIODITIS_TEST_PROBES
  delete process.env.TRIODITIS_TEST_STACK
}

let counter = 0
const id = (prefix: string, length: number) => {
  counter++
  const bytes = new Uint8Array(length)
  crypto.getRandomValues(bytes)
  return `${prefix}${counter}${btoa(String.fromCharCode(...bytes)).replace(/[^A-Za-z0-9]/g, '')}`.slice(0, length)
}

export type Person = { sub: string; sid: string }
export const person = (): Person => ({ sub: id('p', 32).toLowerCase(), sid: id('s', 22) })
export const newSid = () => id('s', 22)
export const newJti = () => id('j', 22)
export const newCtx = () => id('c', 43)

type Mint = {
  kind?: 'session' | 'step'
  key?: keyof Keys
  person?: Person
  /** Seconds. */
  now?: number
  header?: Record<string, unknown>
  /** Claims to set; `undefined` removes one. */
  claims?: Record<string, unknown>
}

/** A token as Core mints it, with whatever `claims` and `header` change. */
export async function mint(keys: Keys, opts: Mint = {}) {
  const kind = opts.kind ?? 'session'
  const key = keys[opts.key ?? (kind === 'step' ? 'step' : 'session')]
  const now = opts.now ?? Math.floor(Date.now() / 1000)
  const who = opts.person ?? person()
  const jti = newJti()
  const claims: Record<string, unknown> = {
    iss: ISSUER,
    aud: kind === 'step' ? STEP_AUD : SESSION_AUD,
    sub: who.sub,
    sid: who.sid,
    gen: 0,
    rep: 1,
    iat: now,
    exp: now + (kind === 'step' ? 60 : 120),
    jti,
    ...(kind === 'step'
      ? { op: 'unlock', ctx: newCtx(), auth_time: now - 30 }
      : { role: 'member', auth_time: now - 30, cred: [], tid: jti }),
    ...opts.claims,
  }
  // `tid` follows an overridden `jti` unless the case sets it.
  if (kind === 'session' && opts.claims && 'jti' in opts.claims && !('tid' in opts.claims)) claims.tid = claims.jti
  for (const [k, value] of Object.entries(claims)) if (value === undefined) delete claims[k]
  const header: Record<string, unknown> = {
    alg: 'ES256',
    typ: kind === 'step' ? STEP_TYP : SESSION_TYP,
    kid: key.kid,
    ...opts.header,
  }
  for (const [k, value] of Object.entries(header)) if (value === undefined) delete header[k]
  const token = await new SignJWT(claims).setProtectedHeader(header as { alg: string }).sign(key.privateKey)
  return { token, claims }
}

/**
 * The caller Convex would make of a token it accepted: the issuer and subject, and the custom
 * claims (Convex shows functions no `iat`, `exp`, `jti`, `aud` or header).
 */
export function caller(t: T, claims: Record<string, unknown>) {
  const { iss, sub, aud: _aud, iat: _iat, exp: _exp, jti: _jti, nbf: _nbf, ...custom } = claims
  return t.withIdentity({ issuer: iss as string, subject: sub as string, ...custom })
}

/** Mints a session token for `who` and claims it as its own bearer. */
export async function signInCore(t: T, keys: Keys, who: Person = person(), claims: Record<string, unknown> = {}) {
  const minted = await mint(keys, { person: who, claims })
  const as = caller(t, minted.claims)
  const result = await as.mutation(api.coreIdentity.claim, { token: minted.token })
  return { as, ...minted, ...result, who }
}
