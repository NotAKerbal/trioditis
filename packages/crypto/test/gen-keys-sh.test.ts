// deploy/scripts/gen-keys.sh makes the server's key pairs with OpenSSL, so an install can
// prepare its settings without Docker or Node. Its keys must be exactly what libsodium makes
// and reads: each public key libsodium's scalar multiplication of its private key, and a
// sealed envelope to it opening with it, through this package.
import { execFileSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'
import { beforeAll, describe, expect, it } from 'vitest'
import sodium from 'libsodium-wrappers-sumo'
import {
  fromBase64Url,
  generateKeyPair,
  keyPairFromPrivateKey,
  open,
  openSealedBox,
  ready,
  seal,
  toBase64Url,
} from '../src/index.ts'

beforeAll(ready)

const script = fileURLToPath(new URL('../../../deploy/scripts/gen-keys.sh', import.meta.url))

function generate(...names: string[]): Map<string, string> {
  const out = execFileSync('sh', [script, ...names], { encoding: 'utf8' })
  const values = new Map<string, string>()
  for (const line of out.trim().split('\n')) {
    const at = line.indexOf('=')
    values.set(line.slice(0, at), line.slice(at + 1))
  }
  return values
}

describe('gen-keys.sh', () => {
  it('prints the bridge and agent-access pairs by default, nothing else', () => {
    expect([...generate().keys()]).toEqual([
      'BRIDGE_PUBLIC_KEY',
      'BRIDGE_PRIVATE_KEY',
      'AGENT_ACCESS_PUBLIC_KEY',
      'AGENT_ACCESS_PRIVATE_KEY',
    ])
  })

  it('gives each private key its libsodium public key, in canonical unpadded base64url', () => {
    for (let i = 0; i < 8; i++) {
      for (const [name, value] of generate()) {
        // What deploy/trioditis and env.sh accept as a key: 43 characters, no stray bits.
        expect(value, name).toMatch(/^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$/)
        expect(toBase64Url(fromBase64Url(value)), name).toBe(value)
      }
      const keys = generate('BRIDGE')
      const privateKey = fromBase64Url(keys.get('BRIDGE_PRIVATE_KEY')!)
      expect(toBase64Url(sodium.crypto_scalarmult_base(privateKey))).toBe(keys.get('BRIDGE_PUBLIC_KEY'))
    }
  })

  it('makes pairs that seal and open with @trioditis/crypto', () => {
    const keys = generate('BRIDGE')
    const server = keyPairFromPrivateKey(fromBase64Url(keys.get('BRIDGE_PRIVATE_KEY')!))
    const recipient = { publicKey: fromBase64Url(keys.get('BRIDGE_PUBLIC_KEY')!) }
    const context = { kind: 'message', ownerUserId: 'user_1', objectId: 'evt_1' } as const
    const envelope = seal(new TextEncoder().encode('marker'), [recipient, generateKeyPair()], context)
    expect(new TextDecoder().decode(open(envelope, server, context))).toBe('marker')
    // And a sealed box, as clients seal sends and login input to the bridge key.
    const box = sodium.crypto_box_seal(new TextEncoder().encode('login'), recipient.publicKey)
    expect(new TextDecoder().decode(openSealedBox(box, server))).toBe('login')
  })

  it('makes a new pair every time', () => {
    expect(generate('BRIDGE').get('BRIDGE_PRIVATE_KEY')).not.toBe(generate('BRIDGE').get('BRIDGE_PRIVATE_KEY'))
  })

  it('refuses a name that could break an env line', () => {
    expect(() => execFileSync('sh', [script, 'BRIDGE=x'], { stdio: 'pipe' })).toThrow()
  })
})
