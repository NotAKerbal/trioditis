// The arguments each proof of possession covers, in order (lib/proof.ts' `argumentsHash`, and a
// step token's `ctx`): one definition for the server, which rebuilds them from the call, and for
// clients, which sign them (exported as `@trioditis/backend/proofFields`). Pure, no imports.

export type Fields = readonly (string | number | null)[]

type PasswordWrap = { nonce: string; ct: string; params: { salt: string; opslimit: number; memlimit: number } }
type Wrap = { nonce: string; ct: string }
type Device = { deviceId: string; sigPublicKey: string; label: string }

/** `keys.setup`: the identity, its signing key, its wraps and, in core mode, this device. */
export function setupFields(args: {
  publicKey: string
  signingPublicKey: string
  password?: PasswordWrap
  recovery: Wrap
  device?: Device
}): Fields {
  const { publicKey, signingPublicKey, password, recovery, device } = args
  return [
    publicKey,
    signingPublicKey,
    password?.nonce ?? null,
    password?.ct ?? null,
    password?.params.salt ?? null,
    password?.params.opslimit ?? null,
    password?.params.memlimit ?? null,
    recovery.nonce,
    recovery.ct,
    device?.deviceId ?? null,
    device?.sigPublicKey ?? null,
    device?.label ?? null,
  ]
}

/** `keys.putBackup`. */
export function backupFields(args: {
  kind: string
  nonce: string
  ct: string
  credentialId?: string
  prfSalt?: string
  expectedRevision: number
}): Fields {
  return [args.kind, args.nonce, args.ct, args.credentialId ?? null, args.prfSalt ?? null, args.expectedRevision]
}

/** `keys.removePasskeyBackup` and `keys.removePasskey`. */
export function removePasskeyFields(which: 'removePasskeyBackup' | 'removePasskey', credentialId: string): Fields {
  return [which, credentialId]
}

/** `account.changePassword` (with `expectedRevision`) and `account.resetPassword` (without). */
export function passwordFields(args: PasswordWrap & { expectedRevision?: number }): Fields {
  const { nonce, ct, params } = args
  return [nonce, ct, params.salt, params.opslimit, params.memlimit, args.expectedRevision ?? null]
}

/** `devices.enroll`. */
export function enrollFields(device: Device): Fields {
  return [device.deviceId, device.sigPublicKey, device.label]
}

/** `devices.unlock`'s step token and `devices.revoke`'s proof and step token. */
export function deviceIdFields(deviceId: string): Fields {
  return [deviceId]
}

/** `keys.rotate`: the new identity, its recovery wrap, the wrap for the other devices, and the history wrap. */
export function rotateFields(args: {
  publicKey: string
  signingPublicKey: string
  recovery: Wrap
  rotation: Wrap & { salt: string }
  history: Wrap
  fromKv: number
}): Fields {
  const { publicKey, signingPublicKey, recovery, rotation, history, fromKv } = args
  return [
    publicKey,
    signingPublicKey,
    recovery.nonce,
    recovery.ct,
    rotation.salt,
    rotation.nonce,
    rotation.ct,
    history.nonce,
    history.ct,
    fromKv,
  ]
}

/** `keys.reset`: a new identity in place of one the person can no longer open. */
export function resetFields(args: {
  publicKey: string
  signingPublicKey: string
  recovery: Wrap
  device?: Device
  fromKv: number
}): Fields {
  const { publicKey, signingPublicKey, recovery, device, fromKv } = args
  return [
    publicKey,
    signingPublicKey,
    recovery.nonce,
    recovery.ct,
    device?.deviceId ?? null,
    device?.sigPublicKey ?? null,
    device?.label ?? null,
    fromKv,
  ]
}
