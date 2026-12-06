import {
  fromBase64Url,
  generateKeyPair,
  generateRecoveryKey,
  keyId,
  legacyProofPlaintext,
  newPasswordParams,
  passwordKey,
  ready,
  seal,
  sealBox,
  signingKeyPair,
  signProof,
  toBase64Url,
  unwrapIdentityKey,
  wrapIdentityKey,
} from '@trioditis/crypto'
import { passwordFields } from '@trioditis/backend/proofFields'
import { beforeAll, describe, expect, it } from 'vitest'
import { ResetRefused, resetPassword, type ResetInfo, type ResetServer } from '../src/features/auth/password-reset.ts'

beforeAll(ready)

const derive = async (password: string, email: string) => `auth:${email}:${password}`

/** A server for an account whose key has a recovery backup, recording what the reset sent. */
function account() {
  const identity = generateKeyPair()
  const kid = keyId(identity.publicKey)
  const recovery = generateRecoveryKey()
  const userId = 'u1'
  const info: ResetInfo = {
    userId,
    email: 'sam@x.test',
    key: {
      kid,
      publicKey: toBase64Url(identity.publicKey),
      recovery: wrapIdentityKey(identity.privateKey, recovery.bytes, { userId, kid, kind: 'recovery' }),
      passwordParams: { ...newPasswordParams(), opslimit: 4 },
    },
  }
  const nonce = toBase64Url(crypto.getRandomValues(new Uint8Array(32)))
  const sent: Parameters<ResetServer['reset']>[0][] = []
  const server: ResetServer = {
    info: async () => info,
    challenge: async () => ({ kind: 'signature', nonce, sid: 'reset/r1', expiresAt: Date.now() + 60_000 }),
    reset: async (args) => {
      sent.push(args)
      return null
    },
  }
  return { identity, kid, recovery, info, server, sent, nonce }
}

describe('resetting a forgotten password', { timeout: 30_000 }, () => {
  it('re-wraps the key with the new password and proves it, with the recovery key', async () => {
    const a = account()
    const email = await resetPassword(
      a.server,
      'token',
      { recoveryKey: a.recovery.text, newPassword: 'new password!!' },
      derive,
    )
    expect(email).toBe('sam@x.test')
    const [args] = a.sent
    expect(args).toMatchObject({ token: 'token', newAuthPassword: 'auth:sam@x.test:new password!!' })
    // Never weaker than the backup it replaces.
    expect(args!.newWrap!.params.opslimit).toBe(4)
    const opened = unwrapIdentityKey(
      args!.newWrap!,
      passwordKey('new password!!', args!.newWrap!.params),
      { userId: 'u1', kid: a.kid, kind: 'password' },
      a.identity.publicKey,
    )
    expect(opened.privateKey).toEqual(a.identity.privateKey)
    // The proof is an SK signature over the reset and the new wrap, never anything opened.
    // (Ed25519 is deterministic: the expected signature is the one SK makes over that message.)
    const context = { iss: 'local', userId: 'u1', sid: 'reset/r1', op: 'reset', kv: 1 }
    const signing = signingKeyPair(a.identity.privateKey)
    expect(args!.proof).toEqual({
      nonce: a.nonce,
      signature: signProof(signing, context, fromBase64Url(a.nonce), passwordFields(args!.newWrap!)),
    })
  })

  it('answers a legacy challenge only when it has the legacy form: a sealed content key reveals nothing', async () => {
    const a = account()
    const signing = signingKeyPair(a.identity.privateKey)
    // A hostile server hands over a message's sealed content key as the challenge.
    const envelope = seal(new Uint8Array([1]), [{ publicKey: a.identity.publicKey }], {
      kind: 'message',
      ownerUserId: 'u1',
      objectId: 'm1',
    })
    const hostile = {
      ...a.server,
      challenge: async () => ({ kind: 'legacy' as const, sealed: envelope.keys[0]!.sk, expiresAt: 0 }),
    }
    await expect(
      resetPassword(hostile, 't', { recoveryKey: a.recovery.text, newPassword: 'new password!!' }, derive),
    ).rejects.toThrow()
    expect(a.sent).toEqual([])
    // A real legacy challenge is answered with its plaintext and SK's signature over it.
    const plaintext = legacyProofPlaintext('u1', signing.publicKey, crypto.getRandomValues(new Uint8Array(32)))
    const sealed = toBase64Url(sealBox(plaintext, a.identity.publicKey))
    const legacy = { ...a.server, challenge: async () => ({ kind: 'legacy' as const, sealed, expiresAt: 0 }) }
    await resetPassword(legacy, 't', { recoveryKey: a.recovery.text, newPassword: 'new password!!' }, derive)
    expect(a.sent[0]!.legacy).toMatchObject({
      signingPublicKey: toBase64Url(signing.publicKey),
      plaintext: toBase64Url(plaintext),
    })
    expect(a.sent[0]!.proof).toBeUndefined()
  })

  it('sends nothing for a recovery key that isn’t this account’s, or isn’t one at all', async () => {
    const a = account()
    await expect(
      resetPassword(a.server, 't', { recoveryKey: generateRecoveryKey().text, newPassword: 'new password!!' }, derive),
    ).rejects.toThrow(ResetRefused)
    await expect(
      resetPassword(a.server, 't', { recoveryKey: 'not a key', newPassword: 'new password!!' }, derive),
    ).rejects.toThrow(ResetRefused)
    expect(a.sent).toEqual([])
  })

  it('says so for a link that no longer works, and for a key with no recovery backup', async () => {
    const a = account()
    await expect(
      resetPassword(
        { ...a.server, info: async () => null },
        't',
        { recoveryKey: '', newPassword: 'x'.repeat(12) },
        derive,
      ),
    ).rejects.toThrow(/expired or was already used/)
    const noRecovery = { ...a.info, key: { ...a.info.key!, recovery: null } }
    await expect(
      resetPassword(
        { ...a.server, info: async () => noRecovery },
        't',
        { recoveryKey: '', newPassword: 'x'.repeat(12) },
        derive,
      ),
    ).rejects.toThrow(/no recovery key backup/)
    expect(a.sent).toEqual([])
  })

  it('resets an account with no key yet with the new password alone', async () => {
    const a = account()
    const server = { ...a.server, info: async () => ({ ...a.info, key: null }) }
    await resetPassword(server, 't', { recoveryKey: '', newPassword: 'new password!!' }, derive)
    expect(a.sent).toEqual([{ token: 't', newAuthPassword: 'auth:sam@x.test:new password!!' }])
  })
})
