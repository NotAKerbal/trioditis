import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest'
import { api, components, internal } from '../convex/_generated/api'
import { demoEnabled } from '../convex/demo'
import { PROBE_SUBJECT } from '../convex/lib/coreIdentity'
import { SETUP_TOKEN, setup, signIn, type T } from './setup'
import { caller, coreMode, type Keys, localMode, makeKeys, mint, newSid, signInCore, testProbes } from './coreTokens'

// What core mode refuses at the service itself (ADR 0016 of the v2 repository, §1, §10.8; slice
// 1d): local accounts and the setup token, local administration, password resets, MCP; Core's probe
// token (`project.sh core-auth-check`), which reaches `coreIdentity.probe` and nothing else; and the
// phase-2 connected-account fixture, which only a check stack's probes switch on.

const ORIGIN = 'https://trioditis.test'

let keys: Keys
beforeAll(async () => {
  keys = await makeKeys()
})
beforeEach(() => coreMode(keys))
afterEach(() => localMode())

const code = async (call: Promise<unknown>) => {
  try {
    await call
  } catch (error) {
    const data = (error as { data?: { code?: string } }).data
    return data?.code ?? String(error)
  }
  return 'accepted'
}

async function signUp(t: T, email: string, invite: string) {
  return await t.fetch('/api/auth/sign-up/email', {
    method: 'POST',
    headers: { 'content-type': 'application/json', origin: ORIGIN, 'x-trioditis-invite': invite },
    body: JSON.stringify({ email, password: 'a-long-test-password', name: email }),
  })
}

const users = (t: T) =>
  t.run(
    async (ctx) =>
      (
        (await ctx.runQuery(components.betterAuth.adapter.findMany, {
          model: 'user',
          paginationOpts: { cursor: null, numItems: 100 },
        })) as { page: unknown[] }
      ).page.length,
  )
const sessions = (t: T) =>
  t.run(
    async (ctx) =>
      (
        (await ctx.runQuery(components.betterAuth.adapter.findMany, {
          model: 'session',
          paginationOpts: { cursor: null, numItems: 100 },
        })) as { page: unknown[] }
      ).page.length,
  )

describe('Core probe token (core-auth-check)', () => {
  const probeToken = () => mint(keys, { person: { sub: PROBE_SUBJECT, sid: newSid() } })

  it('passes Convex’s check and Messages’ own, saying the issuer and both epochs', async () => {
    const t = setup()
    const { token, claims } = await probeToken()
    expect(await caller(t, claims).query(api.coreIdentity.probe, { token })).toEqual({
      issuer: claims.iss,
      rep: 1,
      tokenRep: 1,
    })
  })

  it('is never claimed, so it provisions nothing and reaches nothing else', async () => {
    const t = setup()
    const { token, claims } = await probeToken()
    const refused = await caller(t, claims)
      .mutation(api.coreIdentity.claim, { token })
      .then(
        () => 'accepted',
        (error) => (error as { data?: { reason?: string } }).data?.reason,
      )
    expect(refused).toBe('reserved subject')
    expect(await t.run(async (ctx) => (await ctx.db.query('members').collect()).length)).toBe(0)
    expect(await caller(t, claims).query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-out' })
  })

  it('refuses a person’s token, another bearer, a forged key and local mode', async () => {
    const t = setup()
    const person = await mint(keys)
    expect(await code(caller(t, person.claims).query(api.coreIdentity.probe, { token: person.token }))).toBe(
      'probeRefused',
    )
    const probe = await probeToken()
    const other = await probeToken()
    expect(await code(caller(t, other.claims).query(api.coreIdentity.probe, { token: probe.token }))).toBe(
      'probeRefused',
    )
    const forged = await mint(keys, { key: 'rogue', person: { sub: PROBE_SUBJECT, sid: newSid() } })
    expect(await code(caller(t, forged.claims).query(api.coreIdentity.probe, { token: forged.token }))).toBe(
      'probeRefused',
    )
    expect(await code(t.query(api.coreIdentity.probe, { token: probe.token }))).toBe('probeRefused')
    localMode()
    expect(await code(caller(t, probe.claims).query(api.coreIdentity.probe, { token: probe.token }))).toBe(
      'probeRefused',
    )
  })
})

describe('local accounts in core mode', () => {
  it('refuses sign-up, the setup token’s first admin included, and makes no account', async () => {
    const t = setup()
    const response = await signUp(t, 'first@example.com', SETUP_TOKEN)
    expect(response.status).toBe(403)
    expect(await users(t)).toBe(0)
    expect(await t.mutation(internal.members.reserveAdmission, { email: 'a@example.com', tokenHash: 'x' })).toEqual({
      allowed: false,
    })
  })

  it('refuses sign-in to an account made before, and makes no session', async () => {
    const t = setup()
    localMode()
    expect((await signUp(t, 'old@example.com', SETUP_TOKEN)).status).toBe(200)
    const before = await sessions(t)
    coreMode(keys)
    const response = await t.fetch('/api/auth/sign-in/email', {
      method: 'POST',
      headers: { 'content-type': 'application/json', origin: ORIGIN },
      body: JSON.stringify({ email: 'old@example.com', password: 'a-long-test-password' }),
    })
    expect(response.status).toBe(403)
    expect(await sessions(t)).toBe(before)
    // And a session made earlier counts for nothing (lib/session.ts' Core branch).
    expect(await t.withIdentity({ subject: 'old', sessionId: 'x' }).query(api.members.me, {})).toBeNull()
  })

  it('has no impersonation route at all', async () => {
    const t = setup()
    for (const path of ['/api/auth/admin/impersonate-user', '/api/auth/admin/stop-impersonating']) {
      const response = await t.fetch(path, { method: 'POST', headers: { origin: ORIGIN } })
      expect(response.status).toBe(404)
    }
  })
})

describe('local administration and password resets in core mode', () => {
  it('refuses every one, to a Core admin too', async () => {
    const t = setup()
    const admin = await signInCore(t, keys, undefined, { role: 'admin' })
    const as = admin.as
    const invitationId = await t.run((ctx) =>
      ctx.db.insert('invitations', {
        email: 'x@example.com',
        tokenHash: 'x',
        role: 'member',
        invitedBy: 'someone',
        expiresAt: Date.now() + 60_000,
      }),
    )
    const page = { paginationOpts: { cursor: null, numItems: 10 } }
    const calls: [string, () => Promise<unknown>][] = [
      ['invite', () => as.mutation(api.members.invite, { email: 'x@example.com', role: 'member' })],
      ['invitations', () => as.query(api.members.invitations, page)],
      ['list', () => as.query(api.members.list, page)],
      ['issuePasswordReset', () => as.mutation(api.members.issuePasswordReset, { userId: 'someone' })],
      ['removeMember', () => as.mutation(api.members.removeMember, { userId: 'someone' })],
      ['removedCleanup', () => as.query(api.members.removedCleanup, page)],
      ['retryCleanup', () => as.mutation(api.members.retryCleanup, { userId: 'someone' })],
      ['revokeInvitation', () => as.mutation(api.members.revokeInvitation, { invitationId })],
      ['resetInfo', () => as.query(api.account.resetInfo, { token: 'x' })],
      ['resetChallenge', () => as.mutation(api.account.resetChallenge, { token: 'x', signingPublicKey: 'x' })],
    ]
    for (const [name, call] of calls) expect([name, await code(call())]).toEqual([name, 'notInCoreMode'])
  })
})

describe('MCP in core mode', () => {
  it('answers 404 on every route, and the same deployment in local mode serves them', async () => {
    const t = setup()
    for (const [path, method] of [
      ['/mcp', 'POST'],
      ['/mcp', 'GET'],
      ['/.well-known/oauth-authorization-server', 'GET'],
      ['/.well-known/oauth-protected-resource', 'GET'],
      ['/mcp/oauth/register', 'POST'],
      ['/mcp/oauth/authorize', 'GET'],
      ['/mcp/oauth/token', 'POST'],
      ['/mcp/oauth/revoke', 'POST'],
    ] as const) {
      expect([path, method, (await t.fetch(path, { method })).status]).toEqual([path, method, 404])
    }
    localMode()
    expect((await t.fetch('/.well-known/oauth-authorization-server')).status).toBe(200)
  })

  it('refuses consent', async () => {
    const t = setup()
    const admin = await signInCore(t, keys, undefined, { role: 'admin' })
    expect(await code(admin.as.action(api.mcp.authorize, { requestId: 'x', approve: true }))).toBe('notInCoreMode')
  })

  it('refuses a member’s agent key made in local mode once core mode is on', async () => {
    const t = setup()
    localMode()
    await signIn(t, 'alex', 'admin')
    const minted = (await t.action(internal.mcp.createApiKeyForUser, {
      userId: 'alex',
      scopes: ['read'],
      name: 'test',
    })) as unknown as { apiKey?: string; key?: string } | string
    const apiKey = typeof minted === 'string' ? minted : (minted.apiKey ?? minted.key ?? '')
    const call = () =>
      t.fetch('/mcp', {
        method: 'POST',
        headers: {
          authorization: `Bearer ${apiKey}`,
          'content-type': 'application/json',
          accept: 'application/json, text/event-stream',
        },
        body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/list', params: {} }),
      })
    expect((await call()).status).toBe(200)
    coreMode(keys)
    expect((await call()).status).toBe(404)
  })
})

describe('the connected-account fixture (phase 2)', () => {
  it('is on only on a check stack: core mode, the fixture probe, its marker and a loopback Core', () => {
    expect(demoEnabled()).toBe(false)
    testProbes('fixture')
    expect(demoEnabled()).toBe(true)
    process.env.TRIODITIS_TEST_STACK = '0'
    expect(demoEnabled()).toBe(false)
    testProbes('step')
    expect(demoEnabled()).toBe(false)
    testProbes('fixture')
    process.env.TRIODITIS_CORE_ISSUER = 'https://home.example.com'
    expect(demoEnabled()).toBe(false)
    coreMode(keys)
    testProbes('fixture')
    localMode()
    process.env.TRIODITIS_TEST_STACK = '1'
    process.env.TRIODITIS_TEST_PROBES = 'fixture'
    expect(demoEnabled()).toBe(false)
  })
})
