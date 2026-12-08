import { readFileSync } from 'node:fs'
import sodium from 'libsodium-wrappers-sumo'
import { beforeAll, describe, expect, it } from 'vitest'
import {
  ambientContext,
  type BridgeCommand,
  COMMAND_KINDS,
  CommandError,
  commandContext,
  commandDigest,
  commandOp,
  commandSignatureMessage,
  encodeCommand,
  fromBase64Url,
  mediaHash,
  ready,
  sealedHash,
  signCommandDigest,
  signedPayload,
  toBase64Url,
} from '../src/index.ts'

// The canonical command's vectors, written by the Go verifier's tests
// (apps/bridge-host/internal/command): the same bytes, digest and signature from here.
const vectors = JSON.parse(readFileSync(new URL('../testdata/command-vectors.json', import.meta.url), 'utf8')) as {
  skSeed: string
  skPublic: string
  commands: {
    name: string
    fields: Record<string, unknown> & { kind: string; version: number }
    canonicalHex: string
    digest: string
    op: string
    signature: string
  }[]
  ambient: { userId: string; sk: string; kv: number; ctx: string }
  sealed: { v: 1; nonce: string; ct: string; keys: { kid: string; sk: string }[]; hash: string }
  media: { ciphertextHex: string; hash: string }
  signatureMessage: { digest: string; hex: string }
}

beforeAll(ready)

const commandOf = (fields: Record<string, unknown>) => {
  const { version, ...rest } = fields
  expect(version).toBe(1)
  return rest as unknown as BridgeCommand
}

describe('the canonical command (the Go verifier’s vectors)', () => {
  it('encodes every kind to the same bytes, digest and signature', () => {
    const sk = sodium.crypto_sign_seed_keypair(fromBase64Url(vectors.skSeed))
    expect(toBase64Url(sk.publicKey)).toBe(vectors.skPublic)
    const kinds = new Set<string>()
    for (const v of vectors.commands) {
      const canonical = encodeCommand(commandOf(v.fields))
      expect(sodium.to_hex(canonical), v.name).toBe(v.canonicalHex)
      expect(commandContext(canonical), v.name).toBe(v.digest)
      expect(commandOp(v.fields.kind as BridgeCommand['kind']), v.name).toBe(v.op)
      // Ed25519 is deterministic: the same signature as Go's.
      expect(signCommandDigest(commandDigest(canonical), sk.privateKey), v.name).toBe(v.signature)
      kinds.add(v.fields.kind)
    }
    expect([...kinds].sort()).toEqual([...COMMAND_KINDS])
  })

  it('has the ambient context, the sealed and media hashes and the signature message', () => {
    expect(ambientContext(vectors.ambient.userId, vectors.ambient.sk, vectors.ambient.kv)).toBe(vectors.ambient.ctx)
    expect(sealedHash(vectors.sealed)).toBe(vectors.sealed.hash)
    expect(mediaHash(sodium.from_hex(vectors.media.ciphertextHex))).toBe(vectors.media.hash)
    expect(sodium.to_hex(commandSignatureMessage(fromBase64Url(vectors.signatureMessage.digest)))).toBe(
      vectors.signatureMessage.hex,
    )
  })

  it('refuses what isn’t a kind’s schema', () => {
    const send = commandOf(vectors.commands.find((v) => v.name === 'send')!.fields)
    const bad: Record<string, Partial<BridgeCommand> & Record<string, unknown>> = {
      'an unknown kind': { kind: 'schedule' as BridgeCommand['kind'] },
      'a field of another kind': { network: 'whatsapp' },
      'a field no kind has': { notAfter: 5 },
      'no chat': { chat: undefined },
      'a chat ID with a space': { chat: 'a b' },
      'a short send ID': { sendId: 'short' },
      'an issuer with a path': { iss: 'https://home.example.test/x' },
      'a fractional epoch': { rep: 1.5 },
      'an incarnation of 0': { incarnation: 0 },
      'eleven attachments': { attachments: Array(11).fill(vectors.sealed.hash) },
      'an attachment not a hash': { attachments: ['x'] },
    }
    for (const [name, change] of Object.entries(bad)) {
      expect(() => encodeCommand({ ...send, ...change } as BridgeCommand), name).toThrow(CommandError)
    }
    const react = commandOf(vectors.commands.find((v) => v.name === 'react')!.fields)
    expect(() => encodeCommand({ ...react, key: 'a\u0000b' })).toThrow(CommandError)
    const start = commandOf(vectors.commands.find((v) => v.name === 'chat start by contact')!.fields)
    expect(() => encodeCommand({ ...start, payload: vectors.sealed.hash })).toThrow(CommandError)
    expect(() => commandSignatureMessage(new Uint8Array(31))).toThrow(CommandError)
  })

  it('keeps the ledger commands to a row, its revision and a network, on the cleanup grant', () => {
    for (const name of ['login cleanup', 'manual done']) {
      const good = commandOf(vectors.commands.find((v) => v.name === name)!.fields)
      expect(commandOp(good.kind)).toBe('cleanup')
      const bad: Record<string, Partial<BridgeCommand>> = {
        'an uppercase row': { row: good.row!.toUpperCase() },
        'a short row': { row: good.row!.slice(1) },
        'a revision of 0': { revision: 0 },
        'no network': { network: undefined },
        'an account': { account: 'acct_Zx9' },
        'a payload': { payload: vectors.sealed.hash },
      }
      for (const [what, change] of Object.entries(bad)) {
        expect(() => encodeCommand({ ...good, ...change } as BridgeCommand), `${name}: ${what}`).toThrow(CommandError)
      }
    }
  })

  it('relays as one payload: the command, the signature, the grant and the sealed payload', () => {
    const v = vectors.commands[0]!
    const canonical = sodium.from_hex(v.canonicalHex)
    const payload = JSON.parse(signedPayload(canonical, v.signature, 'g.r.ant', vectors.sealed))
    expect(Object.keys(payload)).toEqual(['v', 'command', 'sig', 'grant', 'sealed'])
    expect(sodium.to_hex(fromBase64Url(payload.command))).toBe(v.canonicalHex)
  })
})
