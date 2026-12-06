// The identity's signing key, proofs of possession, and device copies (ADR 0016 of the v2
// repository, §3; docs/architecture/client-api.md, Proving the device has the key).
//
// A person's identity is their X25519 key IK, which decrypts, and an Ed25519 key SK, which signs
// and never decrypts. SK is derived from IK's private key (keyed BLAKE2b, its own label), so every
// wrap of IK is a wrap of both: no backup format changes, and IK and SK always travel together.
//
// Every proof is an SK signature over a framed message the server can rebuild: the purpose, the
// deployment, the person, the session, the operation, the identity version, a single-use server
// nonce and a hash of the operation's own arguments. The decrypting key never runs on anything
// the server chose, so no proof can be turned into a decryption oracle, as the old sealed-box
// challenge could (a server that sent a message's sealed content key got it back opened).

import sodium from 'libsodium-wrappers-sumo'
import { SealError, toBase64Url, type KeyPair } from './index.ts'

const enc = (text: string) => sodium.from_string(text)
const NONCE_BYTES = 32
const HASH_BYTES = 32

/** The parts, each as a 4-byte big-endian length and its bytes (strings as UTF-8): one reading only. */
export function frame(parts: readonly (string | Uint8Array)[]): Uint8Array {
  const bytes = parts.map((part) => (typeof part === 'string' ? enc(part) : part))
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

/** BLAKE2b-256 of the operation's arguments, in a fixed order, as JSON (UTF-8). */
export function argumentsHash(fields: readonly (string | number | null)[]): Uint8Array {
  return sodium.crypto_generichash(HASH_BYTES, enc(JSON.stringify(fields)), null)
}

/**
 * A step token's `ctx` (ADR §1): the hash of the operation and its own arguments, base64url
 * (43 characters). The server computes it from the call and requires the token to name it.
 */
export function stepContext(op: string, fields: readonly (string | number | null)[]): string {
  return toBase64Url(
    sodium.crypto_generichash(HASH_BYTES, enc(JSON.stringify(['trioditis/v1/step', op, ...fields])), null),
  )
}

/** The identity's Ed25519 signing key, derived from IK's private key. */
export function signingKeyPair(identityPrivateKey: Uint8Array): KeyPair {
  if (identityPrivateKey.length !== 32) throw new SealError('An identity key is 32 bytes')
  const seed = sodium.crypto_generichash(32, enc('trioditis/v1/signing-key'), identityPrivateKey)
  try {
    const { publicKey, privateKey } = sodium.crypto_sign_seed_keypair(seed)
    return { publicKey, privateKey }
  } finally {
    sodium.memzero(seed)
  }
}

export interface ProofContext {
  /** The deployment: Core's issuer in core mode, `local` for Messages' own accounts. */
  iss: string
  userId: string
  /** The sign-in: the lease's `sid` in core mode, the Better Auth session id otherwise. */
  sid: string
  op: string
  /** The identity version. */
  kv: number
}

/** In local mode (Messages' own accounts) every proof names this deployment. */
export const LOCAL_ISSUER = 'local'

function checkNonce(nonce: Uint8Array) {
  if (nonce.length !== NONCE_BYTES) throw new SealError('A challenge is 32 bytes')
}

/** What an SK proof signs (ADR §3, Proof of possession). */
export function proofMessage(context: ProofContext, nonce: Uint8Array, argsHash: Uint8Array): Uint8Array {
  checkNonce(nonce)
  if (argsHash.length !== HASH_BYTES) throw new SealError('An arguments hash is 32 bytes')
  const { iss, userId, sid, op, kv } = context
  return frame(['trioditis/v1/proof', iss, userId, sid, op, String(kv), nonce, argsHash])
}

/** An SK proof: the detached Ed25519 signature over `proofMessage`, base64url. */
export function signProof(
  signing: KeyPair,
  context: ProofContext,
  nonce: Uint8Array,
  fields: readonly (string | number | null)[],
): string {
  return toBase64Url(
    sodium.crypto_sign_detached(proofMessage(context, nonce, argumentsHash(fields)), signing.privateKey),
  )
}

export interface UnlockContext {
  iss: string
  userId: string
  sid: string
  deviceId: string
  kv: number
  op: string
}

/**
 * What a device's `K_sig` signs to have its share released (ADR §3, Flows): the person, the
 * session, the device, the identity version, the operation, the nonce, and the hash of the PIN
 * proof or of `none`, so a captured signature can't go with another PIN attempt or operation.
 */
export function unlockMessage(
  context: UnlockContext,
  nonce: Uint8Array,
  pinProof: Uint8Array | null = null,
): Uint8Array {
  checkNonce(nonce)
  const pin = sodium.crypto_generichash(HASH_BYTES, pinProof ?? enc('none'), null)
  const { iss, userId, sid, deviceId, kv, op } = context
  return frame(['trioditis/v1/unlock', iss, userId, sid, deviceId, String(kv), op, nonce, pin])
}

// The last legacy proof (ADR §3): an install from before signing keys adds SK at its next unlock
// by opening one sealed box from the server, but returns what it opened only if it has exactly
// this form, which no content key has.

export const LEGACY_PROOF_LABEL = 'trioditis/v1/legacy-proof'
const HEX_USER_ID = /^[0-9a-f]{32}$/
/** 25 bytes of label, the 32-character `userId`, the SK hash and the nonce. */
export const LEGACY_PROOF_BYTES = 25 + 32 + 32 + 32

/** BLAKE2b-256 of the signing public key being added. */
export function signingKeyHash(signingPublicKey: Uint8Array): Uint8Array {
  return sodium.crypto_generichash(HASH_BYTES, signingPublicKey, null)
}

/** The plaintext a legacy challenge seals: label ‖ user tag (ASCII hex) ‖ SK hash ‖ nonce. */
/**
 * The person as the legacy proof names them: 32 lowercase hex characters. A Core member's
 * `userId` is that already; a member of Messages' own accounts has a Better Auth id instead,
 * named by the first 16 bytes of its BLAKE2b-256, in hex.
 */
export function legacyUserTag(userId: string): string {
  if (HEX_USER_ID.test(userId)) return userId
  if (!userId) throw new SealError('A legacy proof names a person')
  return sodium.to_hex(sodium.crypto_generichash(32, enc(userId), null).subarray(0, 16))
}

export function legacyProofPlaintext(userId: string, signingPublicKey: Uint8Array, nonce: Uint8Array): Uint8Array {
  checkNonce(nonce)
  const out = new Uint8Array(LEGACY_PROOF_BYTES)
  out.set(enc(LEGACY_PROOF_LABEL), 0)
  out.set(enc(legacyUserTag(userId)), 25)
  out.set(signingKeyHash(signingPublicKey), 57)
  out.set(nonce, 89)
  return out
}

/**
 * Opens a legacy challenge and returns its plaintext only if it is exactly a legacy proof for
 * this person and this signing key, with the signature over it that the server also requires.
 * Anything else (a sealed content key, another person's or another key's proof) is refused.
 */
export function openLegacyProof(sealed: Uint8Array, identity: KeyPair, userId: string, signing: KeyPair) {
  let opened: Uint8Array
  try {
    opened = sodium.crypto_box_seal_open(sealed, identity.publicKey, identity.privateKey)
  } catch {
    throw new SealError('That wasn’t sealed to this key')
  }
  const nonce = opened.subarray(89)
  const expected = opened.length === LEGACY_PROOF_BYTES ? legacyProofPlaintext(userId, signing.publicKey, nonce) : null
  if (!expected || !sodium.memcmp(expected, opened)) {
    sodium.memzero(opened)
    throw new SealError('That isn’t a legacy proof for this key')
  }
  return {
    plaintext: toBase64Url(opened),
    signature: toBase64Url(sodium.crypto_sign_detached(opened, signing.privateKey)),
  }
}

// Device copies (ADR §3, Keys and records): `C = AES-GCM(K_dev, XChaCha20-Poly1305(W, identity))`,
// with W derived from the server's per-device share S. The AES-GCM layer is WebCrypto's, with a
// non-extractable key, so it is the device's (the shell's key worker); the inner wrap is here.

export interface DeviceContext {
  iss: string
  userId: string
  deviceId: string
  kv: number
}

export function deviceAssociatedData({ iss, userId, deviceId, kv }: DeviceContext): Uint8Array {
  return enc(`trioditis/v1/device/${iss}/${userId}/${deviceId}/${kv}`)
}

/** W: BLAKE2b-256 keyed by the share over the device's label. Zero it after use. */
export function deviceWrappingKey(share: Uint8Array, deviceId: string): Uint8Array {
  if (share.length !== 32) throw new SealError('A device share is 32 bytes')
  return sodium.crypto_generichash(32, enc(`trioditis/v1/device-wrap/${deviceId}`), share)
}
