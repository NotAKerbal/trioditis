import { ConvexError } from 'convex/values'
import { ed25519 } from '@noble/curves/ed25519.js'
import { p256 } from '@noble/curves/nist.js'
import { blake2b } from '@noble/hashes/blake2.js'
import type { Doc } from '../_generated/dataModel'
import type { MutationCtx } from '../_generated/server'
import { decode, decodedLength, encode } from './envelope'
import type { Fields } from './proofFields'

export type { Fields }

// Proofs of possession (ADR 0016 of the v2 repository, §3; docs/architecture/client-api.md,
// Proving the device has the key), the server's half of packages/crypto's identity.ts: the same
// framed messages, rebuilt here from what the server itself knows, and checked as signatures.
// An SK proof is an Ed25519 signature by the identity's signing key; a device's unlock is an
// ECDSA P-256 signature (WebCrypto, IEEE P1363) by its non-extractable `K_sig`. Neither ever asks
// a device to decrypt anything the server chose. testdata/identity-vectors.json checks both
// halves agree byte for byte.

const utf8 = (text: string) => new TextEncoder().encode(text)
const blake = (bytes: Uint8Array) => blake2b(bytes, { dkLen: 32 })

/** Each part as a 4-byte big-endian length and its bytes (strings as UTF-8). */
export function frame(parts: readonly (string | Uint8Array)[]): Uint8Array {
  const bytes = parts.map((part) => (typeof part === 'string' ? utf8(part) : part))
  const out = new Uint8Array(bytes.reduce((n, part) => n + 4 + part.length, 0))
  const view = new DataView(out.buffer)
  let at = 0
  for (const part of bytes) {
    view.setUint32(at, part.length)
    out.set(part, at + 4)
    at += 4 + part.length
  }
  return out
}

export function argumentsHash(fields: Fields): Uint8Array {
  return blake(utf8(JSON.stringify(fields)))
}

/** A step token's `ctx` for `op` on these arguments (ADR §1). */
export function stepContext(op: string, fields: Fields): string {
  return encode(blake(utf8(JSON.stringify(['trioditis/v1/step', op, ...fields]))))
}

export type ProofContext = { iss: string; userId: string; sid: string; op: string; kv: number }

export function proofMessage(c: ProofContext, nonce: Uint8Array, fields: Fields): Uint8Array {
  return frame(['trioditis/v1/proof', c.iss, c.userId, c.sid, c.op, String(c.kv), nonce, argumentsHash(fields)])
}

export type UnlockContext = { iss: string; userId: string; sid: string; deviceId: string; kv: number; op: string }

export function unlockMessage(c: UnlockContext, nonce: Uint8Array): Uint8Array {
  const pin = blake(utf8('none'))
  return frame(['trioditis/v1/unlock', c.iss, c.userId, c.sid, c.deviceId, String(c.kv), c.op, nonce, pin])
}

/** A canonical base64url Ed25519 public key (32 bytes) that is a valid point. */
export function isSigningKey(text: string): boolean {
  if (decodedLength(text) !== 32) return false
  try {
    ed25519.Point.fromBytes(decode(text))
    return true
  } catch {
    return false
  }
}

/** A canonical base64url P-256 public key, raw uncompressed (65 bytes), on the curve. */
export function isDeviceKey(text: string): boolean {
  if (decodedLength(text) !== 65) return false
  try {
    p256.Point.fromBytes(decode(text)).assertValidity()
    return true
  } catch {
    return false
  }
}

export function verifyEd25519(signature: string, message: Uint8Array, publicKey: string): boolean {
  if (decodedLength(signature) !== 64 || !isSigningKey(publicKey)) return false
  try {
    return ed25519.verify(decode(signature), message, decode(publicKey))
  } catch {
    return false
  }
}

/** WebCrypto's ECDSA P-256 with SHA-256: a 64-byte r‖s signature, either s. */
export function verifyP256(signature: string, message: Uint8Array, publicKey: string): boolean {
  if (decodedLength(signature) !== 64 || !isDeviceKey(publicKey)) return false
  try {
    return p256.verify(decode(signature), message, decode(publicKey), { lowS: false })
  } catch {
    return false
  }
}

/** How long a challenge lasts (ADR §3: two minutes, single use). */
export const CHALLENGE_TTL_MS = 2 * 60 * 1000
/** Outstanding challenges a person may hold; the oldest go first. */
const MAX_OUTSTANDING = 8

export const PROOF_REFUSED = 'proofRefused'
export const refuseProof = (reason: string): never => {
  throw new ConvexError({ code: PROOF_REFUSED, reason })
}

/** What a challenge is bound to when issued (ADR §3, Challenges). */
export type ChallengeBinding = {
  userId: string
  kind: 'sk' | 'device'
  op: string
  sid: string
  /** Core mode: the lease's version, `gen` and `rep` when issued. */
  leaseVersion?: number
  gen?: number
  rep?: number
  kv: number
  deviceId?: string
}

/** A fresh nonce, 32 random bytes, recorded with what it is bound to for two minutes. */
export async function issueNonce(ctx: MutationCtx, binding: ChallengeBinding) {
  const now = Date.now()
  const old = await ctx.db
    .query('proofChallenges')
    .withIndex('by_user', (q) => q.eq('userId', binding.userId))
    .collect()
  const live = old.filter((row) => row.expiresAt > now)
  for (const row of old) if (row.expiresAt <= now) await ctx.db.delete(row._id)
  for (const row of live.slice(0, Math.max(0, live.length - (MAX_OUTSTANDING - 1)))) await ctx.db.delete(row._id)
  const nonce = encode(crypto.getRandomValues(new Uint8Array(32)))
  const expiresAt = now + CHALLENGE_TTL_MS
  await ctx.db.insert('proofChallenges', { ...binding, nonce, expiresAt })
  return { nonce, expiresAt }
}

/**
 * Takes the challenge `nonce` back, in the mutation that does the operation: it must be this
 * person's, unexpired, and bound to exactly `binding` (the same op, sign-in, lease version,
 * generation, epoch, identity version and device). It is deleted here, so of concurrent uses
 * one commits (they conflict on the row) and the rest find nothing. Any refusal throws, which
 * rolls the whole mutation back.
 */
export async function takeNonce(ctx: MutationCtx, nonce: string, binding: ChallengeBinding): Promise<Uint8Array> {
  if (decodedLength(nonce) !== 32) return refuseProof('nonce')
  const row = await ctx.db
    .query('proofChallenges')
    .withIndex('by_nonce', (q) => q.eq('nonce', nonce))
    .unique()
  if (!row) return refuseProof('challenge used or unknown')
  if (row.expiresAt <= Date.now()) return refuseProof('challenge expired')
  const same = (k: keyof ChallengeBinding) => row[k] === binding[k]
  if (!same('userId')) return refuseProof('challenge of another person')
  for (const k of ['kind', 'op', 'sid', 'leaseVersion', 'gen', 'rep', 'kv', 'deviceId'] as const) {
    if (!same(k)) return refuseProof(`challenge for another ${k}`)
  }
  await ctx.db.delete(row._id)
  return decode(nonce)
}

/** The member's current identity version (1 until a rotation). */
export function identityVersion(member: Doc<'members'>) {
  return member.identityVersion ?? 1
}

// The last legacy proof (ADR §3): a member from before signing keys adds SK by opening one
// sealed box whose plaintext has this exact form.

export const LEGACY_LABEL = 'trioditis/v1/legacy-proof'
export const LEGACY_BYTES = 25 + 32 + 32 + 32

/** The person as the legacy proof names them: a 32-hex `userId` as it is, else its hash's first 16 bytes in hex. */
export function legacyUserTag(userId: string): string {
  if (/^[0-9a-f]{32}$/.test(userId)) return userId
  return Array.from(blake(utf8(userId)).subarray(0, 16), (b) => b.toString(16).padStart(2, '0')).join('')
}

export function legacyPlaintext(userId: string, signingPublicKey: string, nonce: Uint8Array): Uint8Array {
  const out = new Uint8Array(LEGACY_BYTES)
  out.set(utf8(LEGACY_LABEL), 0)
  out.set(utf8(legacyUserTag(userId)), 25)
  out.set(blake(decode(signingPublicKey)), 57)
  out.set(nonce, 89)
  return out
}
