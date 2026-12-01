#!/bin/sh
# Prints the server's X25519 key pairs as env lines, without Docker or Node: the bridge key
# (clients seal outbound sends and login input to it) and the agent-access key (the MCP server
# opens granted chats with it). Each key is its raw 32 bytes in unpadded base64url, the form
# @trioditis/crypto uses (toBase64Url) and deploy/trioditis reads back (derive_public_keys).
# Run by install.sh, once per missing pair, with --prepare-only too, so it needs no image.
# packages/crypto/src/gen-keys-sh.test.ts checks its keys against libsodium.
#
#   deploy/scripts/gen-keys.sh [NAME...]     # default: BRIDGE AGENT_ACCESS
#
# Nothing is written to disk: each private key stays in this process's pipes. Needs OpenSSL
# 1.1.1 or later (X25519 in genpkey).
set -eu

die() { echo "gen-keys.sh: $*" >&2; exit 1; }

command -v openssl >/dev/null || die "OpenSSL isn't installed; it makes the server's key pairs."
# "OpenSSL 1.1.1w  11 Sep 2023", "OpenSSL 3.0.13 30 Jan 2024", "LibreSSL 3.3.6": X25519 keys
# came in OpenSSL 1.1.0, raw output in 1.1.1.
version=$(openssl version 2>/dev/null || true)
case "$version" in
  'OpenSSL 1.1.1'* | 'OpenSSL '[3-9].* | 'OpenSSL '[1-9][0-9].*) ;;
  *) die "This needs OpenSSL 1.1.1 or later to make X25519 keys; this is ${version:-unknown}." ;;
esac

# The DER forms' fixed prefixes for X25519 (RFC 8410): PKCS #8 private keys, then SPKI public
# keys. The 32 bytes after each are the key.
private_prefix=302e020100300506032b656e04220420
public_prefix=302a300506032b656e032100

hex() { od -An -v -tx1 | tr -d ' \n'; }
b64url() { base64 | tr -d '\n=' | tr '+/' '-_'; }

[ $# -gt 0 ] || set -- BRIDGE AGENT_ACCESS
for name in "$@"; do
  case "$name" in *[!A-Z_]* | '') die "Key pair names are capital letters and _ ($name)." ;; esac
  # The private key as DER, carried as base64 text between the steps (a shell variable can't
  # hold its raw bytes).
  der=$(openssl genpkey -algorithm X25519 -outform DER | base64 | tr -d '\n') || die "openssl couldn't make a key."
  private_hex=$(printf '%s' "$der" | base64 -d | hex)
  public_hex=$(printf '%s' "$der" | base64 -d | openssl pkey -inform DER -pubout -outform DER | hex) ||
    die "openssl couldn't derive a public key."
  [ "${#private_hex}" = 96 ] && [ "${private_hex%"${private_hex#????????????????????????????????}"}" = "$private_prefix" ] ||
    die "openssl's private key isn't the X25519 PKCS #8 form expected."
  [ "${#public_hex}" = 88 ] && [ "${public_hex%"${public_hex#????????????????????????}"}" = "$public_prefix" ] ||
    die "openssl's public key isn't the X25519 SPKI form expected."
  private=$(printf '%s' "$der" | base64 -d | tail -c 32 | b64url)
  public=$(printf '%s' "$der" | base64 -d | openssl pkey -inform DER -pubout -outform DER | tail -c 32 | b64url)
  [ "${#private}" = 43 ] && [ "${#public}" = 43 ] || die "A key didn't come out as 32 bytes."
  printf '%s_PUBLIC_KEY=%s\n%s_PRIVATE_KEY=%s\n' "$name" "$public" "$name" "$private"
done
