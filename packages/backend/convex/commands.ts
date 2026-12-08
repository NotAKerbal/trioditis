import { ConvexError, v } from 'convex/values'
import { mutation } from './_generated/server'
import { requireMember } from './lib/access'
import { identityMode } from './lib/coreIdentity'
import { queueCommand } from './lib/outbox'
import { network } from './validators'

// Core mode's commands (ADR 0016 of the v2 repository, §7, phase 3 slice 3b). A person's device
// signs each command with its SK and asks Core for a grant naming the command's digest; the
// backend only relays the two, with the sealed payload the command names, as one opaque string,
// to the bridge host that verifies them (apps/bridge-host/internal/connector/verify.go). It builds
// no command of its own and reads nothing in this one: `queueSend`, `markRead` and the rest are
// refused in core mode (lib/outbox.ts), and so is every command the server would otherwise make.

/** The relayed payload's limit: the host's (a 64 KiB sealed payload, base64url, and the rest). */
export const MAX_SIGNED_BYTES = 128 * 1024

/**
 * The longest a relayed command waits: a grant's (60 s, 120 s for the ambient grant) and Core's
 * 5 s of skew. The row ends at the grant's own `exp` (`expiresAt`, which the device reads from the
 * grant it relays) and never later than this: not after upstream's 24 h (`lib/send.ts`), which
 * stays on the device as its intent.
 */
export const RELAY_MAX_MS = 125_000

/**
 * Relays a device's signed command for the bridge host of `network`: by its account's host when
 * it names `loginId`, after the chat's earlier commands when it names `chatId` (both the caller's
 * own, else refused). The row and its payload end at `expiresAt` (ms, the grant's `exp`). What
 * the payload says is the bridge host's to check; the backend can drop or delay it, nothing more.
 */
export const relay = mutation({
  args: {
    signed: v.string(),
    network,
    expiresAt: v.number(),
    loginId: v.optional(v.string()),
    chatId: v.optional(v.id('chats')),
  },
  returns: v.id('outbox'),
  handler: async (ctx, { signed, network, expiresAt, loginId, chatId }) => {
    if (identityMode() !== 'core') throw new ConvexError({ code: 'notAvailable', message: 'Not available here.' })
    const member = await requireMember(ctx)
    if (signed.length === 0 || signed.length > MAX_SIGNED_BYTES) throw new ConvexError('That command is too long.')
    const now = Date.now()
    if (!Number.isFinite(expiresAt) || expiresAt <= now) throw new ConvexError('That command has expired.')
    let route: { loginId?: string; chatId?: typeof chatId } = {}
    if (chatId) {
      const chat = await ctx.db.get(chatId)
      if (!chat || chat.userId !== member.userId || chat.network !== network) {
        throw new ConvexError('That chat doesn’t exist.')
      }
      route = { loginId: chat.loginId, chatId }
    } else if (loginId !== undefined) {
      const account = await ctx.db
        .query('networkAccounts')
        .withIndex('by_login', (q) => q.eq('network', network).eq('loginId', loginId))
        .unique()
      if (!account || account.userId !== member.userId) throw new ConvexError('That account doesn’t exist.')
      route = { loginId }
    }
    return await queueCommand(
      ctx,
      {
        userId: member.userId,
        network,
        ...route,
        payload: { type: 'signed' },
        state: 'queued',
        attempts: 0,
        createdAt: now,
        expiresAt: Math.min(expiresAt, now + RELAY_MAX_MS),
      },
      undefined,
      signed,
    )
  },
})
