import { readFileSync } from 'node:fs'
import { beforeAll, describe, expect, it } from 'vitest'
import {
  fromBase64Url,
  generateKeyPair,
  keyId,
  newPasswordParams,
  openLegacyProof,
  passwordKey,
  ready,
  signingKeyPair,
  signProof,
  toBase64Url,
  unwrapIdentityKey,
  wrapIdentityKey,
} from '@trioditis/crypto'
import { api } from '../convex/_generated/api'
import {
  argumentsHash,
  frame,
  legacyPlaintext,
  proofMessage,
  stepContext,
  unlockMessage,
  verifyEd25519,
} from '../convex/lib/proof'
import { backupFields, setupFields } from '../convex/lib/proofFields'
import { setup, signIn, type T } from './setup'

// The server's half of the proofs (lib/proof.ts) against packages/crypto's fixed vectors, and the
// last legacy proof: a member from before signing keys adds SK at their next unlock.

beforeAll(ready)

const vectors = JSON.parse(
  readFileSync(new URL('../../crypto/testdata/identity-vectors.json', import.meta.url), 'utf8'),
)
const hex = (bytes: Uint8Array) => Buffer.from(bytes).toString('hex')

describe('the server’s proof formats', () => {
  it('match packages/crypto byte for byte', () => {
    expect(hex(frame(vectors.frame.parts))).toBe(vectors.frame.hex)
    expect(hex(argumentsHash(vectors.argumentsHash.fields))).toBe(vectors.argumentsHash.hex)
    expect(stepContext(vectors.stepContext.op, vectors.stepContext.fields)).toBe(vectors.stepContext.ctx)
    const { context, nonce, fields, messageHex, signature } = vectors.proof
    const message = proofMessage(context, fromBase64Url(nonce), fields)
    expect(hex(message)).toBe(messageHex)
    expect(verifyEd25519(signature, message, vectors.signingPublicKey)).toBe(true)
    expect(verifyEd25519(signature, message, vectors.identityPublicKey)).toBe(false)
    expect(hex(unlockMessage(vectors.unlock.context, fromBase64Url(vectors.unlock.nonce)))).toBe(
      vectors.unlock.messageHex,
    )
    const nonceBytes = fromBase64Url(vectors.legacy.nonce)
    expect(hex(legacyPlaintext(vectors.legacy.userId, vectors.signingPublicKey, nonceBytes))).toBe(
      vectors.legacy.plaintextHex,
    )
    expect(hex(legacyPlaintext(vectors.legacy.betterAuthUserId, vectors.signingPublicKey, nonceBytes))).toBe(
      vectors.legacy.betterAuthPlaintextHex,
    )
  })
})

/** Sam from before signing keys: an identity with both backups, no SK. */
async function legacySam(t: T) {
  const sam = await signIn(t, 'sam', 'member', false)
  const identity = generateKeyPair()
  const kid = keyId(identity.publicKey)
  const params = newPasswordParams()
  const password = wrapIdentityKey(identity.privateKey, passwordKey('old password!!', params), {
    userId: 'sam',
    kid,
    kind: 'password',
  })
  const recovery = wrapIdentityKey(identity.privateKey, new Uint8Array(32).fill(3), {
    userId: 'sam',
    kid,
    kind: 'recovery',
  })
  await t.run(async (ctx) => {
    const member = (await ctx.db.query('members').first())!
    await ctx.db.patch(member._id, { identityPublicKey: toBase64Url(identity.publicKey), identityKid: kid })
    for (const [kind, wrap] of [
      ['password', { ...password, params }],
      ['recovery', recovery],
    ] as const) {
      await ctx.db.insert('keyBackups', { userId: 'sam', kid, kind, ...wrap, revision: 1, createdAt: Date.now() })
    }
  })
  return { sam, identity, kid, params }
}

const sidOf = async (as: Awaited<ReturnType<typeof signIn>>) =>
  await as.run(async (ctx) => (await ctx.auth.getUserIdentity())!.sessionId as string)

describe('the last legacy proof', () => {
  it('adds the signing key, after which signature proofs work, and leaves every wrap usable', async () => {
    const t = setup()
    const { sam, identity, kid, params } = await legacySam(t)
    const signing = signingKeyPair(identity.privateKey)
    const signingPublicKey = toBase64Url(signing.publicKey)
    expect((await sam.query(api.keys.identity, {})).signingPublicKey).toBeNull()
    // A signature proof can't be checked yet: the app is told to finish updating.
    const { nonce } = await sam.mutation(api.keys.challenge, { op: 'backup' })
    const wrap = wrapIdentityKey(identity.privateKey, new Uint8Array(32).fill(4), {
      userId: 'sam',
      kid,
      kind: 'recovery',
    })
    const args = { kind: 'recovery' as const, ...wrap, expectedRevision: 1 }
    await expect(
      sam.mutation(api.keys.putBackup, { ...args, proof: { nonce, signature: toBase64Url(new Uint8Array(64)) } }),
    ).rejects.toMatchObject({ data: { code: 'signingKeyMissing' } })

    // An interrupted upgrade (a challenge never answered) changes nothing: the wraps still open.
    await sam.mutation(api.keys.legacyChallenge, { signingPublicKey })
    const backups = (await sam.query(api.keys.identity, {})).backups
    const pw = backups.find((b) => b.kind === 'password')!
    expect(
      unwrapIdentityKey(
        pw,
        passwordKey('old password!!', params),
        { userId: 'sam', kid, kind: 'password' },
        identity.publicKey,
      ).privateKey,
    ).toEqual(identity.privateKey)

    // The upgrade itself.
    const { sealed } = await sam.mutation(api.keys.legacyChallenge, { signingPublicKey })
    const answer = openLegacyProof(fromBase64Url(sealed), identity, 'sam', signing)
    await sam.mutation(api.keys.addSigningKey, { signingPublicKey, ...answer })
    expect((await sam.query(api.keys.identity, {})).signingPublicKey).toBe(signingPublicKey)
    // Used up: the same answer again is a no-op for this key, and no challenge is left for any other.
    await sam.mutation(api.keys.addSigningKey, { signingPublicKey, ...answer })
    expect(await t.run(async (ctx) => (await ctx.db.query('keyChallenges').collect()).length)).toBe(1)
    await expect(sam.mutation(api.keys.legacyChallenge, { signingPublicKey })).rejects.toMatchObject({
      data: { code: 'signingKeyExists' },
    })

    // Now signature proofs work.
    const challenge = await sam.mutation(api.keys.challenge, { op: 'backup' })
    const context = { iss: 'local', userId: 'sam', sid: await sidOf(sam), op: 'backup', kv: 1 }
    const signature = signProof(signing, context, fromBase64Url(challenge.nonce), backupFields(args))
    expect(await sam.mutation(api.keys.putBackup, { ...args, proof: { nonce: challenge.nonce, signature } })).toEqual({
      revision: 2,
    })
  })

  it('refuses an answer of another form, for another key, unsigned, or reused', async () => {
    const t = setup()
    const { sam, identity } = await legacySam(t)
    const signing = signingKeyPair(identity.privateKey)
    const signingPublicKey = toBase64Url(signing.publicKey)
    const { sealed } = await sam.mutation(api.keys.legacyChallenge, { signingPublicKey })
    const answer = openLegacyProof(fromBase64Url(sealed), identity, 'sam', signing)
    const plaintext = fromBase64Url(answer.plaintext)
    const refused = (args: { signingPublicKey: string; plaintext: string; signature: string }) =>
      expect(sam.mutation(api.keys.addSigningKey, args)).rejects.toMatchObject({ data: { code: 'proofRefused' } })

    const flipped = plaintext.slice()
    flipped[100]! ^= 1
    await refused({ signingPublicKey, plaintext: toBase64Url(flipped), signature: answer.signature })
    await refused({ signingPublicKey, plaintext: toBase64Url(plaintext.subarray(0, 120)), signature: answer.signature })
    await refused({ signingPublicKey, plaintext: answer.plaintext, signature: toBase64Url(new Uint8Array(64)) })
    const other = signingKeyPair(generateKeyPair().privateKey)
    await refused({
      signingPublicKey: toBase64Url(other.publicKey),
      plaintext: answer.plaintext,
      signature: answer.signature,
    })
    // A plaintext of the right form, signed, but never sealed by the server: refused.
    const forged = legacyPlaintext('sam', signingPublicKey, new Uint8Array(32).fill(7))
    const { ed25519 } = await import('@noble/curves/ed25519.js')
    await refused({
      signingPublicKey,
      plaintext: toBase64Url(forged),
      signature: toBase64Url(ed25519.sign(forged, signing.privateKey.subarray(0, 32))),
    })
    expect((await sam.query(api.keys.identity, {})).signingPublicKey).toBeNull()
    // The real answer still works once.
    await sam.mutation(api.keys.addSigningKey, { signingPublicKey, ...answer })
    expect((await sam.query(api.keys.identity, {})).signingPublicKey).toBe(signingPublicKey)
  })

  it('isn’t needed by an account set up with signing keys', async () => {
    const t = setup()
    const sam = await signIn(t, 'sam', 'member', false)
    const identity = generateKeyPair()
    const signing = signingKeyPair(identity.privateKey)
    const recovery = wrapIdentityKey(identity.privateKey, new Uint8Array(32).fill(1), {
      userId: 'sam',
      kid: keyId(identity.publicKey),
      kind: 'recovery',
    })
    const params = newPasswordParams()
    const password = wrapIdentityKey(identity.privateKey, passwordKey('pw pw pw pw', params), {
      userId: 'sam',
      kid: keyId(identity.publicKey),
      kind: 'password',
    })
    const args = {
      publicKey: toBase64Url(identity.publicKey),
      signingPublicKey: toBase64Url(signing.publicKey),
      password: { ...password, params },
      recovery,
    }
    const { nonce } = await sam.mutation(api.keys.challenge, { op: 'setup' })
    const context = { iss: 'local', userId: 'sam', sid: await sidOf(sam), op: 'setup', kv: 1 }
    await sam.mutation(api.keys.setup, {
      ...args,
      proof: { nonce, signature: signProof(signing, context, fromBase64Url(nonce), setupFields(args)) },
    })
    await expect(
      sam.mutation(api.keys.legacyChallenge, { signingPublicKey: args.signingPublicKey }),
    ).rejects.toMatchObject({
      data: { code: 'signingKeyExists' },
    })
  })
})

describe('a key from before signing keys', () => {
  it('can’t be given a signing key by setup, only by the legacy proof', async () => {
    const t = setup()
    const { sam, identity, kid } = await legacySam(t)
    // Someone with Sam's session but not the key names a signing key of their own.
    const intruder = signingKeyPair(generateKeyPair().privateKey)
    const recovery = wrapIdentityKey(identity.privateKey, new Uint8Array(32).fill(9), {
      userId: 'sam',
      kid,
      kind: 'recovery',
    })
    const params = newPasswordParams()
    const args = {
      publicKey: toBase64Url(identity.publicKey),
      signingPublicKey: toBase64Url(intruder.publicKey),
      password: { ...recovery, params },
      recovery,
    }
    const { nonce } = await sam.mutation(api.keys.challenge, { op: 'setup' })
    const context = { iss: 'local', userId: 'sam', sid: await sidOf(sam), op: 'setup', kv: 1 }
    await expect(
      sam.mutation(api.keys.setup, {
        ...args,
        proof: { nonce, signature: signProof(intruder, context, fromBase64Url(nonce), setupFields(args)) },
      }),
    ).rejects.toMatchObject({ data: { code: 'signingKeyMissing' } })
    expect((await sam.query(api.keys.identity, {})).signingPublicKey).toBeNull()
  })
})
