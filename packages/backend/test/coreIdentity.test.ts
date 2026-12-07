import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, internal } from '../convex/_generated/api'
import { setup, signIn } from './setup'
import {
  caller,
  coreMode,
  ISSUER,
  type Keys,
  localMode,
  makeKeys,
  mint,
  newCtx,
  newSid,
  person,
  signInCore,
  testProbes,
} from './coreTokens'

// Core identity (ADR 0016 of the v2 repository, §1–2): claim, the bearer binding of every call,
// provisioning by Core identity, leases and their expiry, and step tokens.

let keys: Keys
beforeAll(async () => {
  keys = await makeKeys()
})
beforeEach(() => coreMode(keys))
afterEach(() => {
  localMode()
  vi.useRealTimers()
})

const refusal = (error: unknown) => (error as { data?: { reason?: string } }).data?.reason

async function claimRefused(t: ReturnType<typeof setup>, token: string, claims: Record<string, unknown>) {
  try {
    await caller(t, claims).mutation(api.coreIdentity.claim, { token })
  } catch (error) {
    return refusal(error) ?? String(error)
  }
  return 'accepted'
}

/**
 * Each case fixes its own `iat` and `exp` from one `now`, so none can depend on when it was minted.
 * The tables run twice: as the clock is, and with a second boundary passing between taking `now`
 * and minting (the clock running from 5 ms before one), which made a 121 s token mint as 120 s
 * before every lifetime and skew case named both ends.
 */
const CLOCKS: [string, string | null][] = [
  ['the clock as it is', null],
  ['a second boundary passing meanwhile', '2026-12-04T12:00:00.995Z'],
]
async function startClock(at: string | null) {
  if (at === null) return Math.floor(Date.now() / 1000)
  vi.useFakeTimers({ toFake: ['Date'], shouldAdvanceTime: true })
  vi.setSystemTime(new Date(at))
  const now = Math.floor(Date.now() / 1000)
  await new Promise((resolve) => setTimeout(resolve, 20))
  return now
}

describe('coreIdentity.claim', () => {
  it('provisions a member by Core identity and binds the bearer', async () => {
    const t = setup()
    const sam = await signInCore(t, keys, person(), { role: 'owner' })
    expect(sam.userId).toMatch(/^[0-9a-f]{32}$/)
    expect(sam.version).toBe(1)
    expect(await sam.as.query(api.coreIdentity.viewer, {})).toEqual({
      state: 'signed-in',
      userId: sam.userId,
      sid: sam.who.sid,
      version: 1,
      role: 'admin',
    })
    expect(await sam.as.query(api.members.me, {})).toEqual({
      userId: sam.userId,
      sessionId: sam.who.sid,
      member: { userId: sam.userId, role: 'admin', identityKid: null },
    })
    await sam.as.mutation(api.preferences.set, { sidebarLayout: 'simple', sessionId: sam.who.sid })
    const member = await t.run((ctx) =>
      ctx.db
        .query('members')
        .withIndex('by_userId', (q) => q.eq('userId', sam.userId))
        .unique(),
    )
    expect(member).toMatchObject({ identityIssuer: ISSUER, identitySubject: sam.who.sub, identityGeneration: 0 })
  })

  it('keeps one member per Core person across sign-ins, and never matches by anything else', async () => {
    const t = setup()
    const who = person()
    const [a, b] = await Promise.all([signInCore(t, keys, who), signInCore(t, keys, { sub: who.sub, sid: newSid() })])
    expect(a.userId).toBe(b.userId)
    const other = await signInCore(t, keys, person())
    expect(other.userId).not.toBe(a.userId)
    const members = await t.run((ctx) => ctx.db.query('members').collect())
    expect(members).toHaveLength(2)
  })

  it.each(CLOCKS)('refuses every token Convex would accept but Core never makes (%s)', async (_, at) => {
    const t = setup()
    const now = await startClock(at)
    const cases: [string, Parameters<typeof mint>[1], string][] = [
      ['typ JWT', { header: { typ: 'JWT' } }, 'ERR_JWT_CLAIM_VALIDATION_FAILED typ'],
      ['typ absent', { header: { typ: undefined } }, 'ERR_JWT_CLAIM_VALIDATION_FAILED typ'],
      ['the step typ', { header: { typ: 'trioditis-messages-step+jwt' } }, 'ERR_JWT_CLAIM_VALIDATION_FAILED typ'],
      ['kid absent', { header: { kid: undefined } }, 'kid absent'],
      ['another key under the kid', { key: 'rogue' }, 'ERR_JWS_SIGNATURE_VERIFICATION_FAILED'],
      ['a key Core never published', { key: 'other' }, 'ERR_JWKS_NO_MATCHING_KEY'],
      ['the step key', { key: 'step' }, 'ERR_JWKS_NO_MATCHING_KEY'],
      ['an audience array', { claims: { aud: ['trioditis:messages', 'x'] } }, 'aud not one string'],
      ['the trailing-slash issuer', { claims: { iss: `${ISSUER}/` } }, 'ERR_JWT_CLAIM_VALIDATION_FAILED iss'],
      ['iat absent', { claims: { iat: undefined, exp: now + 120 } }, 'ERR_JWT_CLAIM_VALIDATION_FAILED iat'],
      ['a lifetime of 121 s', { claims: { iat: now, exp: now + 121 } }, 'lifetime'],
      ['a lifetime of a year', { claims: { iat: now, exp: now + 365 * 86400 } }, 'lifetime'],
      ['iat 30 s ahead', { claims: { iat: now + 30, exp: now + 120 } }, 'ERR_JWT_CLAIM_VALIDATION_FAILED iat'],
      ['tid absent', { claims: { tid: undefined } }, 'ERR_JWT_CLAIM_VALIDATION_FAILED tid'],
      ['tid not the jti', { claims: { tid: 'tttttttttttttttttttttt' } }, 'tid is not the jti'],
      ['a short jti', { claims: { jti: 'abc' } }, 'jti'],
      ['an unknown role', { claims: { role: 'root' } }, 'role'],
      ['a string gen', { claims: { gen: '3' } }, 'gen'],
      ['a malformed cred', { claims: { cred: ['x'] } }, 'cred'],
      ['step claims', { claims: { op: 'unlock', ctx: newCtx() } }, 'step claims in a session token'],
      ['another restore epoch', { claims: { rep: 2 } }, 'restore epoch'],
    ]
    const got: Record<string, string> = {}
    for (const [name, opts, want] of cases) {
      const minted = await mint(keys, opts)
      got[name] = (await claimRefused(t, minted.token, minted.claims)) ?? ''
      expect.soft(got[name], name).toContain(want)
    }
    expect(await t.run((ctx) => ctx.db.query('members').collect())).toEqual([])
  })

  it('refuses a token that isn’t its bearer, or another sign-in’s', async () => {
    const t = setup()
    const who = person()
    const a = await mint(keys, { person: who })
    const b = await mint(keys, { person: who })
    // The bearer is B, the argument A.
    expect(await claimRefused(t, a.token, b.claims)).toBe('the bearer is not this token')
    // Another sign-in of the same person: its own sid.
    const elsewhere = await mint(keys, { person: { sub: who.sub, sid: newSid() } })
    expect(await claimRefused(t, elsewhere.token, { ...elsewhere.claims, sid: who.sid })).toBe('not the caller')
    // No caller at all.
    await expect(t.mutation(api.coreIdentity.claim, { token: a.token })).rejects.toThrow()
  })

  it('refuses every Core token while Core identity is off', async () => {
    localMode()
    const t = setup()
    const minted = await mint(keys)
    expect(await claimRefused(t, minted.token, minted.claims)).toBe('Core identity is off')
  })
})

/** `account.changePassword`'s arguments, none of them valid: only how far the call gets matters. */
const actionArgs = {
  currentAuthPassword: 'x',
  newAuthPassword: 'y',
  newWrap: { nonce: 'n', ct: 'c', params: { alg: 'argon2id13' as const, salt: 's', opslimit: 1, memlimit: 1 } },
  proof: { nonce: 'p', signature: 's' },
  expectedRevision: 0,
}
const signedOut = /signed out/

describe('anyCoreMember (trust-init, phase 3 slice 3a)', () => {
  it('says whether anyone has opened native Messages here', async () => {
    const t = setup()
    expect(await t.query(internal.coreIdentity.anyCoreMember, {})).toBe(false)
    // A member of Messages' own accounts isn't one.
    await t.run((ctx) => ctx.db.insert('members', { userId: 'f'.repeat(32), role: 'member', createdAt: Date.now() }))
    expect(await t.query(internal.coreIdentity.anyCoreMember, {})).toBe(false)
    await signInCore(t, keys, person())
    expect(await t.query(internal.coreIdentity.anyCoreMember, {})).toBe(true)
  })
})

describe('the bearer binding', () => {
  it('lets only a token claim verified reach anything, even with a live lease’s sub and sid', async () => {
    const t = setup()
    const sam = await signInCore(t, keys)
    const now = Math.floor(Date.now() / 1000)
    const shapes: Record<string, Record<string, unknown>> = {
      'well-formed, never claimed': {},
      'well-formed, owner, never claimed': { role: 'owner' },
      'typ JWT': {},
      'iat absent': { iat: undefined, exp: now + 120 },
      'a year long': { iat: now, exp: now + 365 * 86400 },
      'an audience array': { aud: ['trioditis:messages'] },
      'no tid': { tid: undefined },
    }
    for (const [name, claims] of Object.entries(shapes)) {
      const b = await mint(keys, { person: sam.who, claims })
      const as = caller(t, b.claims)
      expect(await as.query(api.coreIdentity.viewer, {}), name).toMatchObject({ state: 'signed-out' })
      expect(await as.query(api.members.me, {}), name).toBeNull()
      await expect(as.mutation(api.preferences.set, { sidebarLayout: 'simple' }), name).rejects.toThrow()
      // A public action: refused as signed out, before anything it does.
      await expect(as.action(api.account.changePassword, actionArgs), name).rejects.toThrow(signedOut)
    }
    // A trailing-slash issuer finds no lease under its issuer.
    const slash = await mint(keys, { person: sam.who, claims: { iss: `${ISSUER}/` } })
    expect(await caller(t, slash.claims).query(api.coreIdentity.viewer, {})).toEqual({
      state: 'signed-out',
      reason: 'not Core',
    })
    // The lease's own token still works.
    expect(await sam.as.query(api.members.me, {})).not.toBeNull()
    // It gets past the action's sign-in check and fails further on (the wrap isn't one), so the
    // refusal above is the binding's.
    const own = await sam.as.action(api.account.changePassword, actionArgs).then(
      () => 'accepted',
      (error: unknown) => String(error),
    )
    expect(own).not.toBe('accepted')
    expect(own).not.toMatch(signedOut)
  })

  it('answers Messages’ own sessions with no one in Core mode', async () => {
    const t = setup()
    const alex = await signIn(t, 'alex')
    expect(await alex.query(api.members.me, {})).toBeNull()
  })
})

describe('leases', () => {
  it('moves forward only, records older tokens without moving, and never stretches', async () => {
    const t = setup()
    const now = Math.floor(Date.now() / 1000)
    const who = person()
    const first = await signInCore(t, keys, who, { iat: now, exp: now + 120 })
    expect(first.expiresAt).toBe((now + 120) * 1000 + 5000)
    // Another tab's older token: recorded (its bearer works) but the lease stays.
    const older = await mint(keys, { person: who, claims: { iat: now - 10, exp: now + 110, role: 'owner' } })
    const olderAs = caller(t, older.claims)
    expect(await olderAs.mutation(api.coreIdentity.claim, { token: older.token })).toMatchObject({
      changed: false,
      version: 1,
      expiresAt: first.expiresAt,
    })
    expect(await olderAs.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-in', role: 'member' })
    // The same token again: nothing moves.
    expect(await first.as.mutation(api.coreIdentity.claim, { token: first.token })).toMatchObject({
      version: 2,
      expiresAt: first.expiresAt,
    })
    // A newer token moves it, and takes the role it names.
    const newer = await mint(keys, { person: who, claims: { iat: now + 1, exp: now + 121, role: 'admin' } })
    const moved = await caller(t, newer.claims).mutation(api.coreIdentity.claim, { token: newer.token })
    expect(moved).toMatchObject({ changed: true, version: 3, expiresAt: (now + 121) * 1000 + 5000 })
    expect(await first.as.query(api.coreIdentity.viewer, {})).toMatchObject({ role: 'admin', version: 3 })
  })

  it('refuses an older generation, and a newer one strands the older tokens', async () => {
    const t = setup()
    const who = person()
    const g1 = await signInCore(t, keys, who, { gen: 1 })
    const g2 = await signInCore(t, keys, who, { gen: 2 })
    expect(g2.version).toBe(2)
    expect(await g1.as.query(api.members.me, {})).toBeNull()
    expect(await g2.as.query(api.members.me, {})).not.toBeNull()
    const stale = await mint(keys, { person: who, claims: { gen: 1 } })
    expect(await claimRefused(t, stale.token, stale.claims)).toBe('older generation')
    // Another sign-in of the person, from before the rise: refused there too.
    const otherSid = await mint(keys, { person: { sub: who.sub, sid: newSid() }, claims: { gen: 1 } })
    expect(await claimRefused(t, otherSid.token, otherSid.claims)).toBe('older generation')
  })

  it('ends at expiresAt: live reads re-run signed out; a superseded job deletes nothing', async () => {
    vi.useFakeTimers()
    const t = setup()
    const who = person()
    const a = await signInCore(t, keys, who)
    vi.advanceTimersByTime(60_000)
    const b = await signInCore(t, keys, who)
    // Version 1's job is due first and finds version 2: nothing is deleted.
    vi.advanceTimersByTime(66_000)
    await t.finishInProgressScheduledFunctions()
    expect(await b.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-in', version: 2 })
    expect(await a.as.query(api.members.me, {})).not.toBeNull()
    // Version 2's job deletes the lease and its tokens.
    vi.advanceTimersByTime(60_000)
    await t.finishAllScheduledFunctions(vi.runAllTimers)
    expect(await b.as.query(api.coreIdentity.viewer, {})).toEqual({ state: 'signed-out', reason: 'no lease' })
    expect(await t.run((ctx) => ctx.db.query('coreLeaseTokens').collect())).toEqual([])
    expect(await t.run((ctx) => ctx.db.query('coreLeases').collect())).toEqual([])
  })

  it('refuses writes at the lease’s end even while the scheduler is stalled', async () => {
    vi.useFakeTimers()
    testProbes('stall-expiry')
    const t = setup()
    const sam = await signInCore(t, keys)
    await sam.as.mutation(api.preferences.set, { sidebarLayout: 'simple' })
    vi.advanceTimersByTime(126_000)
    await t.finishAllScheduledFunctions(vi.runAllTimers)
    // The job ran and deleted nothing: reads still find the lease (the residual), writes don't.
    expect(await t.run((ctx) => ctx.db.query('coreLeases').collect())).toHaveLength(1)
    expect(await sam.as.query(api.members.me, {})).not.toBeNull()
    await expect(sam.as.mutation(api.preferences.set, { sidebarLayout: 'focused' })).rejects.toThrow(/signed out/)
  })

  it('expireLease deletes only the version it was scheduled for', async () => {
    const t = setup()
    const who = person()
    await signInCore(t, keys, who)
    const b = await signInCore(t, keys, who)
    const lease = await t.run((ctx) => ctx.db.query('coreLeases').unique())
    await t.mutation(internal.coreIdentity.expireLease, { id: lease!._id, version: 1 })
    expect(await b.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-in' })
    const key = { issuer: ISSUER, subject: b.who.sub, sid: b.who.sid }
    expect(await t.query(internal.coreIdentity.leaseState, key)).toEqual({ version: 2, expiresAt: lease!.expiresAt })
    await t.mutation(internal.coreIdentity.expireLease, { id: lease!._id, version: 2 })
    expect(await b.as.query(api.coreIdentity.viewer, {})).toMatchObject({ state: 'signed-out' })
    expect(await t.query(internal.coreIdentity.leaseState, key)).toBeNull()
  })
})

describe('step tokens', () => {
  beforeEach(() => {
    testProbes('step')
  })

  async function redeem(as: ReturnType<typeof caller>, token: string, op = 'unlock', ctx?: string) {
    try {
      await as.mutation(api.coreIdentity.probeStep, { token, op, ctx: ctx ?? '' })
      return 'redeemed'
    } catch (error) {
      return refusal(error) ?? String(error)
    }
  }

  it.each(CLOCKS)('redeems once, for its own op, ctx and lease only (%s)', async (_, at) => {
    const t = setup()
    const now = await startClock(at)
    const sam = await signInCore(t, keys)
    const step = (claims: Record<string, unknown> = {}, opts: Partial<Parameters<typeof mint>[1]> = {}) =>
      mint(keys, { kind: 'step', person: sam.who, claims: { op: 'unlock', ...claims }, ...opts })

    const good = await step()
    const ctx = good.claims.ctx as string
    expect(await redeem(sam.as, good.token, 'unlock', ctx)).toBe('redeemed')
    expect(await redeem(sam.as, good.token, 'unlock', ctx)).toBe('replayed')

    const cases: [string, Promise<{ token: string; claims: Record<string, unknown> }>, string, string | null][] = [
      ['another op', step(), 'send', null],
      ['another ctx', step(), 'unlock', newCtx()],
      ['61 s long', step({ iat: now, exp: now + 61 }), 'unlock', null],
      ['an hour long', step({ iat: now, exp: now + 3600 }), 'unlock', null],
      ['iat missing', step({ iat: undefined, exp: now + 60 }), 'unlock', null],
      ['iat 30 s ahead', step({ iat: now + 30, exp: now + 60 }), 'unlock', null],
      ['expired 7 s', step({ iat: now - 67, exp: now - 7 }), 'unlock', null],
      ['typ JWT', step({}, { header: { typ: 'JWT' } }), 'unlock', null],
      ['kid absent', step({}, { header: { kid: undefined } }), 'unlock', null],
      ['signed with the session key', step({}, { key: 'session' }), 'unlock', null],
      ['an audience array', step({ aud: ['trioditis:messages:step'] }), 'unlock', null],
      ['the session audience', step({ aud: 'trioditis:messages' }), 'unlock', null],
      ['another generation', step({ gen: 5 }), 'unlock', null],
      ['another restore epoch', step({ rep: 2 }), 'unlock', null],
      ['another sign-in', step({ sid: newSid() }), 'unlock', null],
      ['a numeric jti', step({ jti: 1234567890123456 }), 'unlock', null],
      ['an unknown op', step({ op: 'drop-tables' }), 'drop-tables', null],
    ]
    for (const [name, pending, op, otherCtx] of cases) {
      const minted = await pending
      const outcome = await redeem(sam.as, minted.token, op, otherCtx ?? (minted.claims.ctx as string))
      expect.soft(outcome, name).not.toBe('redeemed')
    }
    // A session token is no step token.
    expect(await redeem(sam.as, sam.token, 'unlock', ctx)).not.toBe('redeemed')
  })

  it('needs a caller bound to a live lease', async () => {
    vi.useFakeTimers()
    const t = setup()
    const sam = await signInCore(t, keys)
    const fresh = await mint(keys, { kind: 'step', person: sam.who })
    // No caller.
    await expect(
      t.mutation(api.coreIdentity.probeStep, { token: fresh.token, op: 'unlock', ctx: fresh.claims.ctx as string }),
    ).rejects.toThrow()
    // A caller whose bearer was never claimed.
    const unclaimed = await mint(keys, { person: sam.who })
    expect(await redeem(caller(t, unclaimed.claims), fresh.token, 'unlock', fresh.claims.ctx as string)).toBe(
      'caller: token never claimed',
    )
    // A caller of another sign-in.
    const other = await signInCore(t, keys, { sub: sam.who.sub, sid: newSid() })
    expect(await redeem(other.as, fresh.token, 'unlock', fresh.claims.ctx as string)).toBe('not the live lease')
    // A caller whose lease has ended.
    vi.advanceTimersByTime(126_000)
    await t.finishAllScheduledFunctions(vi.runAllTimers)
    const late = await mint(keys, { kind: 'step', person: sam.who })
    expect(await redeem(sam.as, late.token, 'unlock', late.claims.ctx as string)).toBe('caller: no lease')
  })

  it('isn’t offered unless the probe, the test stack’s marker and a loopback Core all say so', async () => {
    const offered = async (iss: string) => {
      const t = setup()
      process.env.TRIODITIS_CORE_ISSUER = iss
      const sam = await signInCore(t, keys, person(), { iss })
      const step = await mint(keys, { kind: 'step', person: sam.who, claims: { iss } })
      try {
        await sam.as.mutation(api.coreIdentity.probeStep, {
          token: step.token,
          op: 'unlock',
          ctx: step.claims.ctx as string,
        })
        return true
      } catch (error) {
        expect(String(error)).toMatch(/notAvailable/)
        return false
      }
    }
    expect(await offered(ISSUER)).toBe(true)
    delete process.env.TRIODITIS_TEST_STACK
    expect(await offered(ISSUER), 'no marker').toBe(false)
    testProbes('step')
    process.env.TRIODITIS_TEST_STACK = 'yes'
    expect(await offered(ISSUER), 'another marker').toBe(false)
    testProbes('stall-expiry')
    expect(await offered(ISSUER), 'another probe').toBe(false)
    testProbes('step')
    expect(await offered('https://home.trioditis.test'), 'a household Core').toBe(false)
    expect(await offered('http://homev2.example:8080'), 'a Core off loopback').toBe(false)
    expect(await offered('http://localhost.example'), 'not loopback').toBe(false)
  })
})

describe('the stall probe', () => {
  it('deletes the lease anyway without the test stack’s marker', async () => {
    vi.useFakeTimers()
    testProbes('stall-expiry')
    delete process.env.TRIODITIS_TEST_STACK
    const t = setup()
    await signInCore(t, keys)
    vi.advanceTimersByTime(126_000)
    await t.finishAllScheduledFunctions(vi.runAllTimers)
    expect(await t.run((ctx) => ctx.db.query('coreLeases').collect())).toEqual([])
  })
})
