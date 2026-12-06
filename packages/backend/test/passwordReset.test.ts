import { beforeAll, describe, expect, it } from 'vitest'
import {
  fromBase64Url,
  generateKeyPair,
  generateRecoveryKey,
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
import { hashPassword, verifyPassword } from 'better-auth/crypto'
import { api, components, internal } from '../convex/_generated/api'
import { passwordFields, setupFields } from '../convex/lib/proofFields'
import { setup, signIn, type T } from './setup'

beforeAll(ready)

/** Sam: a Better Auth user with a password credential, a member with a key set up and both backups. */
async function sam(t: T, { withKey = true, signingKey = true } = {}) {
  const userId = await t.run(async (ctx) => {
    const now = Date.now()
    const user = (await ctx.runMutation(components.betterAuth.adapter.create, {
      input: {
        model: 'user',
        data: { name: 'Sam', email: 'sam@x.test', emailVerified: false, createdAt: now, updatedAt: now },
      },
    })) as { _id: string }
    await ctx.runMutation(components.betterAuth.adapter.create, {
      input: {
        model: 'account',
        data: {
          accountId: user._id,
          providerId: 'credential',
          userId: user._id,
          password: await hashPassword('old auth password'),
          createdAt: now,
          updatedAt: now,
        },
      },
    })
    return user._id
  })
  const as = await signIn(t, userId, 'member', false)
  const identity = generateKeyPair()
  const kid = keyId(identity.publicKey)
  const recovery = generateRecoveryKey()
  if (withKey) {
    const params = newPasswordParams()
    const password = wrapIdentityKey(identity.privateKey, passwordKey('old password!!', params), {
      userId,
      kid,
      kind: 'password',
    })
    const recoveryWrap = wrapIdentityKey(identity.privateKey, recovery.bytes, { userId, kid, kind: 'recovery' })
    const publicKey = toBase64Url(identity.publicKey)
    const signing = signingKeyPair(identity.privateKey)
    const args = {
      publicKey,
      signingPublicKey: toBase64Url(signing.publicKey),
      password: { ...password, params },
      recovery: recoveryWrap,
    }
    const { nonce } = await as.mutation(api.keys.challenge, { op: 'setup' })
    const sid = await as.run(async (ctx) => (await ctx.auth.getUserIdentity())!.sessionId as string)
    const signature = signProof(
      signing,
      { iss: 'local', userId, sid, op: 'setup', kv: 1 },
      fromBase64Url(nonce),
      setupFields(args),
    )
    await as.mutation(api.keys.setup, { ...args, proof: { nonce, signature } })
    // A member from before signing keys: the same key and backups, no SK yet.
    if (!signingKey) {
      await t.run(async (ctx) => {
        const member = (await ctx.db
          .query('members')
          .withIndex('by_userId', (q) => q.eq('userId', userId))
          .unique())!
        await ctx.db.patch(member._id, { signingPublicKey: undefined })
      })
    }
  }
  return { userId, as, identity, kid, recovery }
}

async function credentialHash(t: T, userId: string) {
  return await t.run(async (ctx) => {
    const account = (await ctx.runQuery(components.betterAuth.adapter.findOne, {
      model: 'account',
      where: [{ field: 'userId', value: userId }],
    })) as { password: string }
    return account.password
  })
}

/** What the reset page does with the link's token, the recovery key and a new password. */
async function resetWith(t: T, token: string, recoveryBytes: Uint8Array, newPassword: string) {
  const info = (await t.query(api.account.resetInfo, { token }))!
  const key = info.key!
  const context = { userId: info.userId, kid: key.kid }
  const keyPair = unwrapIdentityKey(
    key.recovery!,
    recoveryBytes,
    { ...context, kind: 'recovery' },
    fromBase64Url(key.publicKey),
  )
  const params = newPasswordParams()
  const wrap = wrapIdentityKey(keyPair.privateKey, passwordKey(newPassword, params), {
    ...context,
    kind: 'password',
  })
  const signing = signingKeyPair(keyPair.privateKey)
  const newWrap = { ...wrap, params }
  const challenge = await t.mutation(api.account.resetChallenge, {
    token,
    signingPublicKey: toBase64Url(signing.publicKey),
  })
  if (challenge.kind === 'legacy') {
    const legacy = openLegacyProof(fromBase64Url(challenge.sealed), keyPair, info.userId, signing)
    return await t.action(api.account.resetPassword, {
      token,
      newAuthPassword: `auth:${newPassword}`,
      newWrap,
      legacy: { signingPublicKey: toBase64Url(signing.publicKey), ...legacy },
    })
  }
  const proofContext = { iss: 'local', userId: info.userId, sid: challenge.sid, op: 'reset', kv: 1 }
  return await t.action(api.account.resetPassword, {
    token,
    newAuthPassword: `auth:${newPassword}`,
    newWrap,
    proof: {
      nonce: challenge.nonce,
      signature: signProof(signing, proofContext, fromBase64Url(challenge.nonce), passwordFields(newWrap)),
    },
  })
}

describe('resetting a forgotten password', { timeout: 60_000 }, () => {
  it('sets the new sign-in password and re-wraps the key with it, together, and ends every session', async () => {
    const t = setup()
    const admin = await signIn(t, 'admin', 'admin')
    const s = await sam(t)
    const { token } = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })

    const info = await t.query(api.account.resetInfo, { token })
    expect(info).toMatchObject({ userId: s.userId, email: 'sam@x.test', key: { kid: s.kid } })

    await resetWith(t, token, s.recovery.bytes, 'new password!!')

    expect(await verifyPassword({ hash: await credentialHash(t, s.userId), password: 'auth:new password!!' })).toBe(
      true,
    )
    const backup = (await t.run(async (ctx) => await ctx.db.query('keyBackups').collect())).find(
      (row) => row.userId === s.userId && row.kind === 'password',
    )!
    const opened = unwrapIdentityKey(
      backup,
      passwordKey('new password!!', backup.params!),
      { userId: s.userId, kid: s.kid, kind: 'password' },
      s.identity.publicKey,
    )
    expect(opened.privateKey).toEqual(s.identity.privateKey)
    // Signed out everywhere, and the link is used up.
    expect(await s.as.query(api.members.me, {})).toBeNull()
    expect(await t.query(api.account.resetInfo, { token })).toBeNull()
    await expect(t.mutation(api.account.resetChallenge, { token })).rejects.toThrow(/expired or was already used/)
  })

  it('changes nothing without proof of the key, which only the recovery key gives', async () => {
    const t = setup()
    const admin = await signIn(t, 'admin', 'admin')
    const s = await sam(t)
    const before = await credentialHash(t, s.userId)
    const { token } = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })
    // A different recovery key doesn't open the key.
    await expect(resetWith(t, token, generateRecoveryKey().bytes, 'new password!!')).rejects.toThrow()
    const params = newPasswordParams()
    const forged = wrapIdentityKey(generateKeyPair().privateKey, passwordKey('new password!!', params), {
      userId: s.userId,
      kid: s.kid,
      kind: 'password',
    })
    await expect(
      t.action(api.account.resetPassword, {
        token,
        newAuthPassword: 'auth:new password!!',
        newWrap: { ...forged, params },
        proof: { nonce: toBase64Url(new Uint8Array(32)), signature: toBase64Url(new Uint8Array(64)) },
      }),
    ).rejects.toThrow(/proofRefused/)
    await expect(
      t.action(api.account.resetPassword, { token, newAuthPassword: 'auth:new password!!' }),
    ).rejects.toThrow(/recovery key/)
    expect(await credentialHash(t, s.userId)).toBe(before)
    // The link still works for the real recovery key.
    await resetWith(t, token, s.recovery.bytes, 'new password!!')
  })

  it('adds the signing key of an account from before signing keys, by the last legacy proof', async () => {
    const t = setup()
    const admin = await signIn(t, 'admin', 'admin')
    const s = await sam(t, { signingKey: false })
    const { token } = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })
    // Without the signing key it's named, no legacy challenge.
    await expect(t.mutation(api.account.resetChallenge, { token })).rejects.toThrow(/recovery key/)
    await resetWith(t, token, s.recovery.bytes, 'new password!!')
    const member = await t.run(async (ctx) =>
      ctx.db
        .query('members')
        .withIndex('by_userId', (q) => q.eq('userId', s.userId))
        .unique(),
    )
    expect(member?.signingPublicKey).toBe(toBase64Url(signingKeyPair(s.identity.privateKey).publicKey))
    expect(await verifyPassword({ hash: await credentialHash(t, s.userId), password: 'auth:new password!!' })).toBe(
      true,
    )
  })

  it('resets an account that has no key yet with the link alone', async () => {
    const t = setup()
    const admin = await signIn(t, 'admin', 'admin')
    const s = await sam(t, { withKey: false })
    const { token } = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })
    expect((await t.query(api.account.resetInfo, { token }))?.key).toBeNull()
    await t.action(api.account.resetPassword, { token, newAuthPassword: 'auth:new password!!' })
    expect(await verifyPassword({ hash: await credentialHash(t, s.userId), password: 'auth:new password!!' })).toBe(
      true,
    )
  })

  it('is issued only by an admin, for someone else, and works only until it expires or a newer one replaces it', async () => {
    const t = setup()
    const admin = await signIn(t, 'admin', 'admin')
    const s = await sam(t)
    await expect(s.as.mutation(api.members.issuePasswordReset, { userId: s.userId })).rejects.toThrow(/admin/)
    await expect(admin.mutation(api.members.issuePasswordReset, { userId: 'admin' })).rejects.toThrow(/your own/)
    const first = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })
    const second = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })
    expect(await t.query(api.account.resetInfo, { token: first.token })).toBeNull()
    expect(await t.query(api.account.resetInfo, { token: second.token })).not.toBeNull()
    await t.run(async (ctx) => {
      for (const row of await ctx.db.query('passwordResets').collect()) await ctx.db.patch(row._id, { expiresAt: 1 })
    })
    expect(await t.query(api.account.resetInfo, { token: second.token })).toBeNull()
    await expect(t.mutation(api.account.resetChallenge, { token: second.token })).rejects.toThrow(/expired/)
  })

  it('ends every session, however many, and moves the credential version', async () => {
    const t = setup()
    const admin = await signIn(t, 'admin', 'admin')
    const s = await sam(t, { withKey: false })
    await t.run(async (ctx) => {
      for (let i = 0; i < 450; i++) {
        await ctx.runMutation(components.betterAuth.adapter.create, {
          input: {
            model: 'session',
            data: {
              token: `extra-${i}`,
              userId: s.userId,
              expiresAt: Date.now() + 60_000,
              createdAt: Date.now(),
              updatedAt: Date.now(),
            },
          },
        })
      }
    })
    const { token } = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })
    await t.action(api.account.resetPassword, { token, newAuthPassword: 'auth:new password!!' })
    const left = await t.run(async (ctx) => {
      const { page } = (await ctx.runQuery(components.betterAuth.adapter.findMany, {
        model: 'session',
        where: [{ field: 'userId', value: s.userId }],
        paginationOpts: { cursor: null, numItems: 10 },
      })) as { page: unknown[] }
      return page.length
    })
    expect(left).toBe(0)
    expect(await t.query(internal.account.credentialVersionFor, { email: 'sam@x.test' })).toBe(1)
  })
})

describe('a password sign-in racing a reset', () => {
  async function session(t: T, userId: string) {
    return await t.run(async (ctx) => {
      const row = (await ctx.runMutation(components.betterAuth.adapter.create, {
        input: {
          model: 'session',
          data: {
            token: 'racing',
            userId,
            expiresAt: Date.now() + 60_000,
            createdAt: Date.now(),
            updatedAt: Date.now(),
          },
        },
      })) as { _id: string }
      return row._id
    })
  }
  const exists = (t: T, id: string) =>
    t.run(
      async (ctx) =>
        (await ctx.runQuery(components.betterAuth.adapter.findOne, {
          model: 'session',
          where: [{ field: '_id', value: id }],
        })) !== null,
    )

  it('keeps its session when the password didn’t change while it was checked', async () => {
    const t = setup()
    const s = await sam(t, { withKey: false })
    const noted = await t.query(internal.account.credentialVersionFor, { email: 'Sam@X.test ' })
    const id = await session(t, s.userId)
    expect(await t.mutation(internal.account.fenceNewSession, { sessionId: id, userId: s.userId, noted })).toBe(true)
    expect(await exists(t, id)).toBe(true)
  })

  it('ends the session of a sign-in that checked the old password before a reset committed', async () => {
    const t = setup()
    const admin = await signIn(t, 'admin', 'admin')
    const s = await sam(t, { withKey: false })
    // The sign-in notes the version, then checks the old password...
    const noted = await t.query(internal.account.credentialVersionFor, { email: 'sam@x.test' })
    // ...the reset commits meanwhile...
    const { token } = await admin.mutation(api.members.issuePasswordReset, { userId: s.userId })
    await t.action(api.account.resetPassword, { token, newAuthPassword: 'auth:new password!!' })
    // ...and only then does the sign-in's session get made.
    const id = await session(t, s.userId)
    expect(await t.mutation(internal.account.fenceNewSession, { sessionId: id, userId: s.userId, noted })).toBe(false)
    expect(await exists(t, id)).toBe(false)
  })
})
