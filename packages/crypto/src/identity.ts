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
import { fromBase64Url, SealError, toBase64Url, type KeyPair } from './index.ts'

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

// Rotation (ADR 0016 §3, Revoking a device; slice 1c): a new identity, version kv + 1. The server
// keeps two wraps of it, neither of which it can open:
//
// - for the person's remaining devices, the new identity under a key derived from the OLD
//   identity's private key and a 32-byte salt R the server holds and releases only with an active
//   device's share (`devices.unlock`). A remaining device opens its copy, derives the key and takes
//   the new identity; a revoked or lost device that kept the old identity gets no R.
// - for the history, the OLD identity under a key derived from the NEW one, so whoever holds the
//   newest identity can open every older one (messages sealed to them stay readable), and holding
//   an old identity opens nothing newer.
//
// Both keys are keyed BLAKE2b-256 over a frame naming the deployment, the person and the
// versions, with their own labels; both wraps are XChaCha20-Poly1305 with associated data naming
// the same.

export interface RotationContext {
  iss: string
  userId: string
  from: number
  to: number
}

export function rotationAssociatedData({ iss, userId, from, to }: RotationContext): Uint8Array {
  return enc(`trioditis/v1/rotation/${iss}/${userId}/${from}/${to}`)
}

/** The key the old identity and R give for a rotation's wrap of the new identity. Zero it after use. */
export function rotationKey(oldPrivateKey: Uint8Array, salt: Uint8Array, c: RotationContext): Uint8Array {
  if (oldPrivateKey.length !== 32) throw new SealError('An identity key is 32 bytes')
  if (salt.length !== 32) throw new SealError('A rotation salt is 32 bytes')
  return sodium.crypto_generichash(
    HASH_BYTES,
    frame(['trioditis/v1/rotation', c.iss, c.userId, String(c.from), String(c.to), salt]),
    oldPrivateKey,
  )
}

export interface HistoryContext {
  iss: string
  userId: string
  /** The older identity's version, the one wrapped. */
  kv: number
  /** The newer identity's version, whose key wraps it. */
  by: number
}

export function historyAssociatedData({ iss, userId, kv, by }: HistoryContext): Uint8Array {
  return enc(`trioditis/v1/history/${iss}/${userId}/${kv}/${by}`)
}

/** The key a newer identity gives for its wrap of an older one. Zero it after use. */
export function historyKey(newerPrivateKey: Uint8Array, c: HistoryContext): Uint8Array {
  if (newerPrivateKey.length !== 32) throw new SealError('An identity key is 32 bytes')
  return sodium.crypto_generichash(
    HASH_BYTES,
    frame(['trioditis/v1/history', c.iss, c.userId, String(c.kv), String(c.by)]),
    newerPrivateKey,
  )
}

export interface KeyWrap {
  nonce: string
  ct: string
}

/** XChaCha20-Poly1305 of a 32-byte private key under `key`, with `ad`. */
export function sealPrivateKey(privateKey: Uint8Array, key: Uint8Array, ad: Uint8Array): KeyWrap {
  if (key.length !== 32 || privateKey.length !== 32) throw new SealError('Keys are 32 bytes')
  const nonce = sodium.randombytes_buf(24)
  const ct = sodium.crypto_aead_xchacha20poly1305_ietf_encrypt(privateKey, ad, null, nonce, key)
  return { nonce: toBase64Url(nonce), ct: toBase64Url(ct) }
}

/** Opens `sealPrivateKey`'s wrap and checks it holds the X25519 key with `publicKey`; throws otherwise. */
export function openPrivateKey(wrap: KeyWrap, key: Uint8Array, ad: Uint8Array, publicKey: Uint8Array): Uint8Array {
  let privateKey: Uint8Array
  try {
    privateKey = sodium.crypto_aead_xchacha20poly1305_ietf_decrypt(
      null,
      sodium.from_base64(wrap.ct, sodium.base64_variants.URLSAFE_NO_PADDING),
      ad,
      sodium.from_base64(wrap.nonce, sodium.base64_variants.URLSAFE_NO_PADDING),
      key,
    )
  } catch {
    throw new SealError('That wrap doesn’t open with this key')
  }
  if (!sodium.memcmp(sodium.crypto_scalarmult_base(privateKey), publicKey)) {
    sodium.memzero(privateKey)
    throw new SealError('The wrap holds a different key')
  }
  return privateKey
}

/** One older identity as `keys.history` lists it: version `kv`, wrapped by the identity at `by`. */
export interface HistoryWrap extends KeyWrap {
  kv: number
  by: number
  publicKey: string
}

/**
 * Every older identity `rows` holds, opened from the newest one (`newest`, at version `kv`) back:
 * each wrap opens with the key the identity after it gives (`historyKey`) and must hold exactly the
 * public key it names. Newest first. A gap in the chain ends it: what is past the gap is left out.
 * The caller zeroes the private keys when done with them.
 */
export function openHistory(
  newest: { privateKey: Uint8Array; kv: number },
  rows: readonly HistoryWrap[],
  c: { iss: string; userId: string },
): (KeyPair & { kv: number })[] {
  const opened: (KeyPair & { kv: number })[] = []
  let current = newest
  for (const row of [...rows].sort((a, b) => b.kv - a.kv)) {
    if (row.by !== current.kv || row.kv >= row.by) break
    const hc = { iss: c.iss, userId: c.userId, kv: row.kv, by: row.by }
    const key = historyKey(current.privateKey, hc)
    try {
      const publicKey = fromBase64Url(row.publicKey)
      const privateKey = openPrivateKey(row, key, historyAssociatedData(hc), publicKey)
      opened.push({ publicKey, privateKey, kv: row.kv })
      current = { privateKey, kv: row.kv }
    } finally {
      sodium.memzero(key)
    }
  }
  return opened
}
