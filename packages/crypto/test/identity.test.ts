import { readFileSync } from 'node:fs'
import sodium from 'libsodium-wrappers-sumo'
import { beforeAll, describe, expect, it } from 'vitest'
import {
  LEGACY_PROOF_BYTES,
  SealError,
  argumentsHash,
  decodeRecoveryKey,
  deviceAssociatedData,
  deviceWrappingKey,
  frame,
  fromBase64Url,
  generateKeyPair,
  historyAssociatedData,
  historyKey,
  keyPairFromPrivateKey,
  legacyProofPlaintext,
  makeCoreKeySetup,
  makeKeySetup,
  open,
  openHistory,
  openLegacyProof,
  openPrivateKey,
  proofMessage,
  ready,
  rotationAssociatedData,
  rotationKey,
  seal,
  sealPrivateKey,
  signingKeyPair,
  signProof,
  stepContext,
  toBase64Url,
  unlockMessage,
  unwrapIdentityKey,
  wrapIdentityKey,
} from '../src/index.ts'

beforeAll(ready)

const vectors = JSON.parse(readFileSync(new URL('../testdata/identity-vectors.json', import.meta.url), 'utf8'))
const hex = (bytes: Uint8Array) => sodium.to_hex(bytes)

describe('identity vectors (testdata/identity-vectors.json)', () => {
  it('derives the signing key from the identity key', () => {
    const ik = fromBase64Url(vectors.identityPrivateKey)
    expect(toBase64Url(keyPairFromPrivateKey(ik).publicKey)).toBe(vectors.identityPublicKey)
    expect(toBase64Url(signingKeyPair(ik).publicKey)).toBe(vectors.signingPublicKey)
  })

  it('frames, hashes arguments and makes step contexts byte for byte', () => {
    expect(hex(frame(vectors.frame.parts))).toBe(vectors.frame.hex)
    expect(hex(argumentsHash(vectors.argumentsHash.fields))).toBe(vectors.argumentsHash.hex)
    expect(stepContext(vectors.stepContext.op, vectors.stepContext.fields)).toBe(vectors.stepContext.ctx)
  })

  it('builds and signs proofs, and unlock messages, byte for byte', () => {
    const { context, nonce, fields, messageHex, signature } = vectors.proof
    const message = proofMessage(context, fromBase64Url(nonce), argumentsHash(fields))
    expect(hex(message)).toBe(messageHex)
    const signing = signingKeyPair(fromBase64Url(vectors.identityPrivateKey))
    expect(signProof(signing, context, fromBase64Url(nonce), fields)).toBe(signature)
    expect(sodium.crypto_sign_verify_detached(fromBase64Url(signature), message, signing.publicKey)).toBe(true)
    expect(hex(unlockMessage(vectors.unlock.context, fromBase64Url(vectors.unlock.nonce)))).toBe(
      vectors.unlock.messageHex,
    )
  })

  it('has the legacy proof plaintext byte for byte: label, userId as ASCII hex, SK hash, nonce', () => {
    const signing = signingKeyPair(fromBase64Url(vectors.identityPrivateKey))
    const plaintext = legacyProofPlaintext(
      vectors.legacy.userId,
      signing.publicKey,
      fromBase64Url(vectors.legacy.nonce),
    )
    expect(plaintext.length).toBe(LEGACY_PROOF_BYTES)
    expect(hex(plaintext)).toBe(vectors.legacy.plaintextHex)
    expect(sodium.to_string(plaintext.subarray(0, 25))).toBe('trioditis/v1/legacy-proof')
    expect(sodium.to_string(plaintext.subarray(25, 57))).toBe(vectors.legacy.userId)
    expect(hex(plaintext.subarray(57, 89))).toBe(vectors.legacy.signingKeyHashHex)
    // A Better Auth id is named by its hash, still as 32 lowercase hex characters.
    const other = legacyProofPlaintext(
      vectors.legacy.betterAuthUserId,
      signing.publicKey,
      fromBase64Url(vectors.legacy.nonce),
    )
    expect(hex(other)).toBe(vectors.legacy.betterAuthPlaintextHex)
    expect(sodium.to_string(other.subarray(25, 57))).toMatch(/^[0-9a-f]{32}$/)
  })

  it('opens the core recovery wrap and the device wrapping key as the vectors say', () => {
    const { wraps, device } = vectors
    const opened = unwrapIdentityKey(
      wraps.coreRecoveryWrap,
      fromBase64Url(wraps.recoveryKey),
      { iss: device.context.iss, userId: device.context.userId, kv: 1, kind: 'recovery' },
      fromBase64Url(vectors.identityPublicKey),
    )
    expect(toBase64Url(opened.privateKey)).toBe(vectors.identityPrivateKey)
    expect(sodium.to_string(deviceAssociatedData(device.context))).toBe(device.associatedData)
    expect(hex(deviceWrappingKey(fromBase64Url(device.share), device.context.deviceId))).toBe(device.wrappingKeyHex)
  })
})

describe('proofs', () => {
  const identity = generateKeyPair()
  const signing = signingKeyPair(identity.privateKey)
  const context = { iss: 'https://home.example', userId: 'u'.repeat(32), sid: 's', op: 'backup', kv: 1 }

  it('refuse a challenge that is not 32 bytes', () => {
    expect(() => signProof(signing, context, new Uint8Array(31), [])).toThrow(SealError)
    expect(() => signProof(signing, context, new Uint8Array(80), [])).toThrow(SealError)
  })

  it('bind every field: a signature for one context or argument list fails for any other', () => {
    const nonce = sodium.randombytes_buf(32)
    const signature = fromBase64Url(signProof(signing, context, nonce, ['a']))
    const verify = (c: typeof context, n: Uint8Array, fields: string[]) =>
      sodium.crypto_sign_verify_detached(signature, proofMessage(c, n, argumentsHash(fields)), signing.publicKey)
    expect(verify(context, nonce, ['a'])).toBe(true)
    expect(verify(context, nonce, ['b'])).toBe(false)
    expect(verify({ ...context, op: 'setup' }, nonce, ['a'])).toBe(false)
    expect(verify({ ...context, sid: 't' }, nonce, ['a'])).toBe(false)
    expect(verify({ ...context, kv: 2 }, nonce, ['a'])).toBe(false)
    expect(verify({ ...context, iss: 'https://other.example' }, nonce, ['a'])).toBe(false)
    expect(verify(context, sodium.randombytes_buf(32), ['a'])).toBe(false)
  })

  it('reveal nothing of a challenge built from a message envelope: the identity key never opens it', () => {
    // A hostile server hands over a message's sealed content key as the "challenge". The old
    // proof opened it and returned the content key; a signature proof only signs those bytes,
    // and the output is a signature anyone with the public key could check, nothing more.
    const envelope = seal(sodium.from_string('secret'), [identity], {
      kind: 'message',
      ownerUserId: 'u',
      objectId: 'm',
    })
    const sealedKey = fromBase64Url(envelope.keys[0]!.sk)
    expect(() => signProof(signing, context, sealedKey, [])).toThrow(SealError) // 80 bytes
    const nonce = sealedKey.subarray(0, 32)
    const contentKey = sodium.crypto_box_seal_open(sealedKey, identity.publicKey, identity.privateKey)
    const proof = fromBase64Url(signProof(signing, context, nonce, []))
    expect(proof.length).toBe(64)
    expect(Buffer.from(proof).includes(Buffer.from(contentKey.subarray(0, 8)))).toBe(false)
    expect(proof).toEqual(
      sodium.crypto_sign_detached(proofMessage(context, nonce, argumentsHash([])), signing.privateKey),
    )
  })
})

describe('the legacy proof', () => {
  const identity = generateKeyPair()
  const signing = signingKeyPair(identity.privateKey)
  const userId = '0123456789abcdef0123456789abcdef'

  it('opens and signs exactly a legacy plaintext for this person and signing key', () => {
    const plaintext = legacyProofPlaintext(userId, signing.publicKey, sodium.randombytes_buf(32))
    const sealed = sodium.crypto_box_seal(plaintext, identity.publicKey)
    const answer = openLegacyProof(sealed, identity, userId, signing)
    expect(fromBase64Url(answer.plaintext)).toEqual(plaintext)
    expect(sodium.crypto_sign_verify_detached(fromBase64Url(answer.signature), plaintext, signing.publicKey)).toBe(true)
  })

  it('refuses a sealed content key, another person’s or another key’s proof, and malformed encodings', () => {
    const nonce = sodium.randombytes_buf(32)
    const refuse = (plaintext: Uint8Array) =>
      expect(() =>
        openLegacyProof(sodium.crypto_box_seal(plaintext, identity.publicKey), identity, userId, signing),
      ).toThrow(SealError)
    refuse(sodium.randombytes_buf(32)) // a content key
    refuse(legacyProofPlaintext('f'.repeat(32), signing.publicKey, nonce))
    refuse(legacyProofPlaintext(userId, signingKeyPair(generateKeyPair().privateKey).publicKey, nonce))
    const good = legacyProofPlaintext(userId, signing.publicKey, nonce)
    refuse(good.subarray(0, LEGACY_PROOF_BYTES - 1))
    refuse(new Uint8Array([...good, 0]))
    const upper = good.slice()
    upper.set(sodium.from_string(userId.toUpperCase()), 25)
    refuse(upper)
    const label = good.slice()
    label[0] = 0x54 // 'T'
    refuse(label)
    expect(() => legacyProofPlaintext('', signing.publicKey, nonce)).toThrow(SealError)
  })
})

describe('setup and wraps', () => {
  it('core setup wraps with the recovery key only, bound to deployment, person and version', () => {
    const identity = generateKeyPair()
    const context = { iss: 'https://home.example', userId: 'a'.repeat(32), kv: 1 }
    const made = makeCoreKeySetup(identity.privateKey, context)
    expect(Object.keys(made.args).sort()).toEqual(['publicKey', 'recovery', 'signingPublicKey'])
    expect(made.args.signingPublicKey).toBe(toBase64Url(signingKeyPair(identity.privateKey).publicKey))
    const rk = decodeRecoveryKey(made.recoveryText)
    const open = (c: object) =>
      unwrapIdentityKey(made.args.recovery, rk, { ...context, kind: 'recovery', ...c }, identity.publicKey)
    expect(open({}).privateKey).toEqual(identity.privateKey)
    for (const other of [
      { iss: 'https://other.example' },
      { userId: 'b'.repeat(32) },
      { kv: 2 },
      { kind: 'passkey' },
    ]) {
      expect(() => open(other)).toThrow(SealError)
    }
    // A local-mode context never opens a core wrap, nor the other way round.
    expect(() =>
      unwrapIdentityKey(
        made.args.recovery,
        rk,
        { userId: context.userId, kid: 'k', kind: 'recovery' },
        identity.publicKey,
      ),
    ).toThrow(SealError)
    const local = wrapIdentityKey(identity.privateKey, rk, { userId: context.userId, kid: 'k', kind: 'recovery' })
    expect(() => unwrapIdentityKey(local, rk, { ...context, kind: 'recovery' }, identity.publicKey)).toThrow(SealError)
  })

  it('local setup names the signing key too', () => {
    const identity = generateKeyPair()
    const made = makeKeySetup(identity.privateKey, 'pw', 'a'.repeat(32))
    expect(made.args.signingPublicKey).toBe(toBase64Url(signingKeyPair(identity.privateKey).publicKey))
  })
})

describe('rotation and history (slice 1c)', () => {
  it('derives the rotation and history keys and associated data byte for byte', () => {
    const { rotation, history } = vectors
    const oldPrivate = fromBase64Url(vectors.identityPrivateKey)
    expect(hex(rotationKey(oldPrivate, fromBase64Url(rotation.salt), rotation.context))).toBe(rotation.keyHex)
    expect(sodium.to_string(rotationAssociatedData(rotation.context))).toBe(rotation.associatedData)
    expect(hex(historyKey(fromBase64Url(rotation.newIdentityPrivateKey), history.context))).toBe(history.keyHex)
    expect(sodium.to_string(historyAssociatedData(history.context))).toBe(history.associatedData)
  })

  it('gives a remaining device the new identity only with the old identity and R, for that rotation', () => {
    const { rotation } = vectors
    const oldPrivate = fromBase64Url(vectors.identityPrivateKey)
    const newPrivate = fromBase64Url(rotation.newIdentityPrivateKey)
    const newPublic = fromBase64Url(rotation.newIdentityPublicKey)
    const salt = fromBase64Url(rotation.salt)
    const ad = rotationAssociatedData(rotation.context)
    const wrap = sealPrivateKey(newPrivate, rotationKey(oldPrivate, salt, rotation.context), ad)
    expect(toBase64Url(openPrivateKey(wrap, rotationKey(oldPrivate, salt, rotation.context), ad, newPublic))).toBe(
      rotation.newIdentityPrivateKey,
    )
    // Without R (another salt), with another old identity, or for another rotation: nothing.
    const otherSalt = sodium.randombytes_buf(32)
    const otherOld = generateKeyPair().privateKey
    expect(() => openPrivateKey(wrap, rotationKey(oldPrivate, otherSalt, rotation.context), ad, newPublic)).toThrow(
      SealError,
    )
    expect(() => openPrivateKey(wrap, rotationKey(otherOld, salt, rotation.context), ad, newPublic)).toThrow(SealError)
    const next = { ...rotation.context, from: 2, to: 3 }
    expect(() =>
      openPrivateKey(wrap, rotationKey(oldPrivate, salt, next), rotationAssociatedData(next), newPublic),
    ).toThrow(SealError)
    expect(() => rotationKey(oldPrivate, salt.subarray(0, 31), rotation.context)).toThrow(SealError)
  })

  it('opens an older identity from the newer one, never the other way', () => {
    const { rotation, history } = vectors
    const oldPrivate = fromBase64Url(vectors.identityPrivateKey)
    const newPrivate = fromBase64Url(rotation.newIdentityPrivateKey)
    const ad = historyAssociatedData(history.context)
    const wrap = sealPrivateKey(oldPrivate, historyKey(newPrivate, history.context), ad)
    expect(
      toBase64Url(
        openPrivateKey(wrap, historyKey(newPrivate, history.context), ad, fromBase64Url(vectors.identityPublicKey)),
      ),
    ).toBe(vectors.identityPrivateKey)
    expect(() =>
      openPrivateKey(wrap, historyKey(oldPrivate, history.context), ad, fromBase64Url(vectors.identityPublicKey)),
    ).toThrow(SealError)
  })

  it('reads a message sealed before the rotation with only the newer identity and the history', () => {
    const { rotation, history } = vectors
    const newest = { privateKey: fromBase64Url(rotation.newIdentityPrivateKey), kv: 2 }
    const context = { iss: history.context.iss, userId: history.context.userId }
    // The vector's wrap and envelope are fixed bytes: any client's port must give the same.
    const [older, ...rest] = openHistory(newest, [history.wrap], context)
    expect(rest).toEqual([])
    expect(older!.kv).toBe(1)
    expect(toBase64Url(older!.privateKey)).toBe(vectors.identityPrivateKey)
    expect(sodium.to_string(open(history.sealed.envelope, older!, history.sealed.context))).toBe(
      history.sealed.plaintext,
    )
    // The newer identity alone opens nothing sealed to the older one.
    expect(() =>
      open(history.sealed.envelope, keyPairFromPrivateKey(newest.privateKey), history.sealed.context),
    ).toThrow(SealError)
    // Another person's, another deployment's or the older identity's own key: nothing.
    expect(() => openHistory(newest, [history.wrap], { ...context, userId: 'f'.repeat(32) })).toThrow(SealError)
    expect(() => openHistory(newest, [history.wrap], { ...context, iss: 'https://other.example' })).toThrow(SealError)
    expect(() => openHistory({ ...newest, privateKey: older!.privateKey }, [history.wrap], context)).toThrow(SealError)
  })

  it('follows a chain of rotations back, newest first, and stops at a gap', () => {
    const ids = [generateKeyPair(), generateKeyPair(), generateKeyPair(), generateKeyPair()]
    const c = { iss: 'https://home.example', userId: '0123456789abcdef0123456789abcdef' }
    const row = (kv: number) => {
      const hc = { ...c, kv, by: kv + 1 }
      return {
        kv,
        by: kv + 1,
        publicKey: toBase64Url(ids[kv - 1]!.publicKey),
        ...sealPrivateKey(ids[kv - 1]!.privateKey, historyKey(ids[kv]!.privateKey, hc), historyAssociatedData(hc)),
      }
    }
    const newest = { privateKey: ids[3]!.privateKey, kv: 4 }
    const all = openHistory(newest, [row(1), row(3), row(2)], c)
    expect(all.map((k) => k.kv)).toEqual([3, 2, 1])
    expect(all.map((k) => toBase64Url(k.privateKey))).toEqual([2, 1, 0].map((i) => toBase64Url(ids[i]!.privateKey)))
    // Without the row for 2, only 3 opens: 1 is past the gap.
    expect(openHistory(newest, [row(1), row(3)], c).map((k) => k.kv)).toEqual([3])
    // A row that names another public key than it holds is refused.
    const wrong = { ...row(3), publicKey: toBase64Url(ids[0]!.publicKey) }
    expect(() => openHistory(newest, [wrong], c)).toThrow(SealError)
  })
})
