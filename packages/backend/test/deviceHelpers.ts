import {
  fromBase64Url,
  generateKeyPair,
  type KeyPair,
  makeCoreKeySetup,
  signingKeyPair,
  signProof,
  stepContext,
  toBase64Url,
  unlockMessage,
} from '@trioditis/crypto'
import { api } from '../convex/_generated/api'
import { deviceIdFields, setupFields } from '../convex/lib/proofFields'
import { ISSUER, type Keys, mint, type Person, type signInCore } from './coreTokens'

// A core-mode person's keys and a browser's device, as the shell's key worker makes and uses them
// (slices 1b and 1c), for tests that act as one.

export type Signed = Awaited<ReturnType<typeof signInCore>>
export type Fields = readonly (string | number | null)[]

export const reason = (error: unknown) => {
  const data = (error as { data?: { code?: string; reason?: string } }).data
  return data?.reason ?? data?.code ?? String(error)
}

export async function refusal(promise: Promise<unknown>) {
  try {
    await promise
  } catch (error) {
    return reason(error)
  }
  return 'accepted'
}

/** A step token for `who`'s sign-in, for `op` on `fields`. */
export async function step(keys: Keys, who: Person, op: string, fields: Fields, claims = {}) {
  return (await mint(keys, { kind: 'step', person: who, claims: { op, ctx: stepContext(op, fields), ...claims } }))
    .token
}

/** A browser's device keys: `K_sig` non-extractable. */
export async function newDevice(label = 'Chrome on Linux') {
  const pair = (await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, false, [
    'sign',
    'verify',
  ])) as CryptoKeyPair
  const raw = new Uint8Array(await crypto.subtle.exportKey('raw', pair.publicKey))
  return {
    deviceId: toBase64Url(crypto.getRandomValues(new Uint8Array(16))),
    sigPublicKey: toBase64Url(raw),
    label,
    kSig: pair.privateKey,
  }
}
export type Device = Awaited<ReturnType<typeof newDevice>>
export const deviceArgs = ({ deviceId, sigPublicKey, label }: Device) => ({ deviceId, sigPublicKey, label })

/** An SK signature for `op` over `fields` with `nonce`, at version `kv`. */
export function sign(sam: Signed, identity: KeyPair, op: string, nonce: string, fields: Fields, kv: number) {
  const context = { iss: ISSUER, userId: sam.userId, sid: sam.who.sid, op, kv }
  return signProof(signingKeyPair(identity.privateKey), context, fromBase64Url(nonce), fields)
}

/** An SK proof for `op` over `fields`, from `sam`'s lease, at version `kv`. */
export async function proof(sam: Signed, identity: KeyPair, op: string, fields: Fields, kv = 1) {
  const { nonce } = await sam.as.mutation(api.keys.challenge, { op })
  return { nonce, signature: sign(sam, identity, op, nonce, fields, kv) }
}

/** The first device's setup. */
export async function setUp(keys: Keys, sam: Signed, device?: Device, identity = generateKeyPair()) {
  const made = makeCoreKeySetup(identity.privateKey, { iss: ISSUER, userId: sam.userId, kv: 1 })
  const args = { ...made.args, ...(device ? { device: deviceArgs(device) } : {}) }
  const fields = setupFields(args)
  const result = await sam.as.mutation(api.keys.setup, {
    ...args,
    proof: await proof(sam, identity, 'setup', fields),
    stepToken: await step(keys, sam.who, 'setup', fields),
  })
  return { ...result, identity, recoveryText: made.recoveryText, args }
}

/** `K_sig`'s signature over the unlock message for `op` at `kv`. */
export async function signDevice(sam: Signed, device: Device, nonce: string, kv: number, op = 'unlock') {
  const message = unlockMessage(
    { iss: ISSUER, userId: sam.userId, sid: sam.who.sid, deviceId: device.deviceId, kv, op },
    fromBase64Url(nonce),
  )
  const signature = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, device.kSig, Uint8Array.from(message))
  return toBase64Url(new Uint8Array(signature))
}

/** An unlock of `device` whose copy is at `kv`. */
export async function unlock(keys: Keys, sam: Signed, device: Device, kv = 1) {
  const { nonce } = await sam.as.mutation(api.devices.challenge, { deviceId: device.deviceId })
  return await sam.as.mutation(api.devices.unlock, {
    deviceId: device.deviceId,
    nonce,
    kv,
    signature: await signDevice(sam, device, nonce, kv),
    stepToken: await step(keys, sam.who, 'unlock', deviceIdFields(device.deviceId)),
  })
}
