import { api } from '@trioditis/backend/api'
import type { Fields } from '@trioditis/backend/proofFields'
import {
  fromBase64Url,
  LOCAL_ISSUER,
  openLegacyProof,
  signingKeyPair,
  signProof,
  toBase64Url,
  type KeyPair,
} from '@trioditis/crypto'
import { convex } from './convex.ts'

/**
 * Proves this device holds the identity, for setting the key up and for changing a key backup:
 * the server gives a one-time challenge for `op` and this signs it with the identity's signing
 * key (SK, derived from the identity key), together with the operation's own arguments
 * (`fields`, from `@trioditis/backend/proofFields`), so the proof can't go with any other call.
 * The identity key itself never opens anything the server chose. Works once, before it expires
 * (two minutes), so get it just before the call it's for. See docs/architecture/client-api.md,
 * Proving the device has the key. `sessionId` is the session the page opened with: the server
 * refuses it for any other (sessionChanged, lib/errors.ts).
 *
 * A key set up before signing keys gets its SK first, by the last legacy proof
 * (`upgradeSigningKey`).
 */
export async function proveKey(
  keyPair: KeyPair,
  session: { userId: string; sessionId: string },
  op: string,
  fields: Fields,
): Promise<{ nonce: string; signature: string }> {
  const signing = signingKeyPair(keyPair.privateKey)
  const kv = await upgradeSigningKey(keyPair, session)
  const { nonce } = await convex.mutation(api.keys.challenge, { op, sessionId: session.sessionId })
  const context = { iss: LOCAL_ISSUER, userId: session.userId, sid: session.sessionId, op, kv }
  return { nonce, signature: signProof(signing, context, fromBase64Url(nonce), fields) }
}

/**
 * Adds the signing key to an identity set up before signing keys (ADR 0016 of the v2
 * repository, §3): the server seals a challenge of one exact form to the identity key, which is
 * opened and answered only if it has that form (`openLegacyProof`), signed by the new signing
 * key. Nothing for a key that has one, or that isn't this account's. Returns the identity version.
 */
export async function upgradeSigningKey(keyPair: KeyPair, session: { userId: string; sessionId: string }) {
  const identity = await convex.query(api.keys.identity, {})
  if (!identity.publicKey || identity.signingPublicKey || identity.publicKey !== toBase64Url(keyPair.publicKey)) {
    return identity.kv
  }
  const signing = signingKeyPair(keyPair.privateKey)
  const signingPublicKey = toBase64Url(signing.publicKey)
  const { sealed } = await convex.mutation(api.keys.legacyChallenge, { signingPublicKey, sessionId: session.sessionId })
  const answer = openLegacyProof(fromBase64Url(sealed), keyPair, session.userId, signing)
  await convex.mutation(api.keys.addSigningKey, { signingPublicKey, ...answer, sessionId: session.sessionId })
  return identity.kv
}
