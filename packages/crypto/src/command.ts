// The canonical bridge command (ADR 0016 of the v2 repository, §7, phase 3 slice 3b): every effect a
// person's device asks of a bridge host, one versioned schema per kind, encoded deterministically.
// Its digest is what the device's SK signs and what the Core grant's `ctx` names. The Go side
// (apps/bridge-host/internal/command) is the verifier's; both encode the same bytes, checked
// against testdata/command-vectors.json, which the Go tests write.
//
// The encoding is the trust formats' framing (`frame`): the domain, the kind, the schema version,
// then each field present as a name and a value, names in ascending order. Every value is a
// string: text as it is, integers in decimal (no sign, no leading zero), booleans `true` or
// `false`, hashes unpadded base64url, a list of hashes joined by commas. An absent optional field
// is left out, never written empty.

import sodium from 'libsodium-wrappers-sumo'
import { frame } from './identity.ts'
import { toBase64Url, type Envelope } from './index.ts'

export const COMMAND_DOMAIN = 'trioditis/v1/bridge'
export const COMMAND_SIGNATURE_DOMAIN = 'trioditis/v1/bridge-command'
export const AMBIENT_GRANT_DOMAIN = 'trioditis/v1/bridge-grant/ambient'
export const SEALED_DOMAIN = 'trioditis/v1/bridge-sealed'
export const COMMAND_VERSION = 1
export const MAX_COMMAND_BYTES = 8 << 10
export const MAX_ATTACHMENTS = 10

export const COMMAND_KINDS = [
  'backfill',
  'chatStart',
  'connect',
  'contacts',
  'disconnect',
  'edit',
  'loginCancel',
  'loginCleanup',
  'loginInput',
  'loginRenew',
  'manualDone',
  'react',
  'read',
  'redact',
  'send',
  'typing',
  'unreact',
] as const
export type CommandKind = (typeof COMMAND_KINDS)[number]

/** A command's fields. Which are set depends on `kind`. */
export interface BridgeCommand {
  kind: CommandKind
  iss: string
  rep: number
  bridgeEpoch: number
  pinEpoch: number
  userId: string
  kv: number
  commandId: string
  account?: string
  chat?: string
  incarnation?: number
  sendId?: string
  replyTo?: string
  payload?: string
  attachments?: string[]
  target?: string
  key?: string
  upTo?: string
  grant?: string
  typing?: boolean
  limit?: number
  before?: string
  request?: string
  ghost?: string
  network?: string
  flow?: string
  session?: string
  step?: string
  /** A ledger row's ID and the revision a ledger command names (3c-2b). */
  row?: string
  revision?: number
}

export class CommandError extends Error {
  override name = 'CommandError'
}

type FieldType = 'int' | 'id' | 'token' | 'user' | 'iss' | 'hash' | 'hashes' | 'key' | 'bool' | 'network' | 'row'
interface Field {
  name: keyof BridgeCommand
  type: FieldType
  optional?: boolean
  min?: number
  max?: number
}

const COMMON: Field[] = [
  { name: 'bridgeEpoch', type: 'int', min: 1 },
  { name: 'commandId', type: 'token' },
  { name: 'iss', type: 'iss' },
  { name: 'kv', type: 'int', min: 1 },
  { name: 'pinEpoch', type: 'int', min: 1 },
  { name: 'rep', type: 'int', min: 1 },
  { name: 'userId', type: 'user' },
]
const IN_CHAT: Field[] = [
  { name: 'account', type: 'id' },
  { name: 'chat', type: 'id' },
  { name: 'incarnation', type: 'int', min: 1 },
]
const TARGET: Field = { name: 'target', type: 'id' }
const PAYLOAD: Field = { name: 'payload', type: 'hash' }
const NETWORK: Field = { name: 'network', type: 'network' }
const SESSION: Field = { name: 'session', type: 'token' }
/** The ledger commands name a row on a network at a revision, nothing more (3c-2b). */
const LEDGER_ROW: Field[] = [NETWORK, { name: 'row', type: 'row' }, { name: 'revision', type: 'int', min: 1 }]

const SCHEMAS: Record<CommandKind, Field[]> = {
  send: [
    ...IN_CHAT,
    { name: 'sendId', type: 'token' },
    PAYLOAD,
    { name: 'replyTo', type: 'id', optional: true },
    { name: 'attachments', type: 'hashes', optional: true },
  ],
  edit: [...IN_CHAT, TARGET, { name: 'sendId', type: 'token' }, PAYLOAD],
  react: [...IN_CHAT, TARGET, { name: 'key', type: 'key' }],
  unreact: [...IN_CHAT, TARGET, { name: 'key', type: 'key' }],
  redact: [...IN_CHAT, TARGET],
  read: [...IN_CHAT, { name: 'upTo', type: 'id' }, { name: 'grant', type: 'token' }],
  typing: [...IN_CHAT, { name: 'typing', type: 'bool' }, { name: 'grant', type: 'token' }],
  backfill: [
    ...IN_CHAT,
    { name: 'limit', type: 'int', min: 1, max: 500 },
    { name: 'before', type: 'id', optional: true },
  ],
  contacts: [{ name: 'account', type: 'id' }],
  chatStart: [
    { name: 'account', type: 'id' },
    { name: 'request', type: 'token' },
    { name: 'ghost', type: 'id', optional: true },
    { name: 'payload', type: 'hash', optional: true },
  ],
  connect: [NETWORK, { name: 'flow', type: 'id', optional: true }],
  loginInput: [NETWORK, SESSION, { name: 'step', type: 'id' }, PAYLOAD],
  loginRenew: [NETWORK, SESSION],
  loginCancel: [NETWORK, SESSION],
  disconnect: [{ name: 'account', type: 'id' }],
  loginCleanup: LEDGER_ROW,
  manualDone: LEDGER_ROW,
}

const FORMS: Partial<Record<FieldType, RegExp>> = {
  token: /^[A-Za-z0-9_-]{16,64}$/,
  user: /^[A-Za-z0-9_-]{1,128}$/,
  iss: /^https?:\/\/[A-Za-z0-9.-]+(:[0-9]{1,5})?$/,
  hash: /^[A-Za-z0-9_-]{43}$/,
  network: /^[a-z][a-z0-9-]{0,31}$/,
  row: /^[0-9a-f]{32}$/,
  // A bridge-assigned ID: printable ASCII with no space or comma.
  id: /^[\x21-\x2b\x2d-\x7e]{1,256}$/,
}

/** Typing and read state ride the ambient grant; every other kind a grant whose `op` is the kind. */
export function isAmbient(kind: CommandKind): boolean {
  return kind === 'read' || kind === 'typing'
}

/**
 * The ledger commands (3c-2b): a cleanup of a ledger row, and the person's word that they removed
 * what it warned about. Both ride the `cleanup` grant (gap 11).
 */
export function isLedgerCommand(kind: CommandKind): boolean {
  return kind === 'loginCleanup' || kind === 'manualDone'
}

/** The grant `op` a command of this kind needs. */
export function commandOp(kind: CommandKind): string {
  if (isAmbient(kind)) return 'ambient'
  return isLedgerCommand(kind) ? 'cleanup' : kind
}

function valueOf(f: Field, value: unknown): string {
  const bad = () => new CommandError(`${String(f.name)} isn't valid`)
  switch (f.type) {
    case 'int': {
      if (!Number.isSafeInteger(value) || (value as number) < (f.min ?? 0)) throw bad()
      if (f.max !== undefined && (value as number) > f.max) throw bad()
      return String(value)
    }
    case 'bool':
      if (typeof value !== 'boolean') throw bad()
      return String(value)
    case 'hashes': {
      const list = value as unknown[]
      if (!Array.isArray(list) || list.length === 0 || list.length > MAX_ATTACHMENTS) throw bad()
      if (!list.every((h) => typeof h === 'string' && FORMS.hash!.test(h))) throw bad()
      return list.join(',')
    }
    case 'key': {
      if (typeof value !== 'string' || value === '') throw bad()
      if (sodium.from_string(value).length > 64 || /[\p{Cc}\p{Cs}]/u.test(value)) throw bad()
      return value
    }
    default:
      if (typeof value !== 'string' || !FORMS[f.type]!.test(value)) throw bad()
      return value
  }
}

/** A command's canonical bytes. Throws CommandError for anything that isn't its kind's schema. */
export function encodeCommand(c: BridgeCommand): Uint8Array {
  const fields = SCHEMAS[c.kind]
  if (!fields) throw new CommandError('unknown kind')
  const schema = [...COMMON, ...fields]
  const allowed = new Set<string>(['kind', ...schema.map((f) => f.name)])
  for (const [name, value] of Object.entries(c)) {
    if (value !== undefined && !allowed.has(name)) throw new CommandError(`${name} isn't a field of ${c.kind}`)
  }
  const values = new Map<string, string>()
  for (const f of schema) {
    const value = c[f.name]
    if (value === undefined) {
      if (!f.optional) throw new CommandError(`${String(f.name)} is required`)
      continue
    }
    values.set(f.name, valueOf(f, value))
  }
  if (c.kind === 'chatStart' && values.has('ghost') === values.has('payload')) {
    throw new CommandError('a chat start names a contact or a sealed identifier, not both')
  }
  const names = [...values.keys()].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0))
  const out = frame([COMMAND_DOMAIN, c.kind, String(COMMAND_VERSION), ...names.flatMap((n) => [n, values.get(n)!])])
  if (out.length > MAX_COMMAND_BYTES) throw new CommandError('too long')
  return out
}

/** BLAKE2b-256 of a command's canonical bytes. */
export function commandDigest(canonical: Uint8Array): Uint8Array {
  return sodium.crypto_generichash(32, canonical, null)
}

/** The `ctx` of a command's own grant: its digest, base64url. */
export function commandContext(canonical: Uint8Array): string {
  return toBase64Url(commandDigest(canonical))
}

/** What SK signs for a command: the signature domain and the digest, framed. */
export function commandSignatureMessage(digest: Uint8Array): Uint8Array {
  if (digest.length !== 32) throw new CommandError('a digest is 32 bytes')
  return frame([COMMAND_SIGNATURE_DOMAIN, digest])
}

/** SK's signature over a command's digest, base64url. */
export function signCommandDigest(digest: Uint8Array, signingPrivateKey: Uint8Array): string {
  return toBase64Url(sodium.crypto_sign_detached(commandSignatureMessage(digest), signingPrivateKey))
}

/** The `ctx` of a person's ambient grant: the hash of their user ID, SK (base64url) and key version. */
export function ambientContext(userId: string, sk: string, kv: number): string {
  return toBase64Url(sodium.crypto_generichash(32, frame([AMBIENT_GRANT_DOMAIN, userId, sk, String(kv)]), null))
}

/** The hash a command names of the sealed payload beside it: version, nonce, ciphertext, each key. */
export function sealedHash(envelope: Envelope): string {
  const parts = [SEALED_DOMAIN, String(envelope.v), envelope.nonce, envelope.ct]
  for (const k of envelope.keys) parts.push(k.kid, k.sk)
  return toBase64Url(sodium.crypto_generichash(32, frame(parts), null))
}

/** The hash a send names of an attachment: BLAKE2b-256 of its ciphertext. */
export function mediaHash(ciphertext: Uint8Array): string {
  return toBase64Url(sodium.crypto_generichash(32, ciphertext, null))
}

/**
 * The payload Messages' backend relays in core mode, as one opaque string: the command's
 * canonical bytes, SK's signature, the Core grant and, for a kind that carries one, the sealed
 * payload whose hash the command names.
 */
export function signedPayload(canonical: Uint8Array, signature: string, grant: string, sealed?: Envelope): string {
  return JSON.stringify({ v: 1, command: toBase64Url(canonical), sig: signature, grant, ...(sealed ? { sealed } : {}) })
}
