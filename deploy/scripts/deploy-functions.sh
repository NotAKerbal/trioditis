#!/bin/sh
# Deploys packages/backend's Convex functions to the bundle's backend and sets the
# deployment's environment. Run by the `functions` service on every `up`, so an upgrade
# that brings new functions applies them.
set -eu
cd /repo/packages/backend

# Every Convex CLI command here (env set, deploy, each migration) must reach only the bundle's
# backend. The CLI also reads deployment selectors from the environment and from dotenv files
# each time it starts, so any other CONVEX_* setting is dropped, and a dotenv file (which the
# image never has: see .dockerignore) stops the job rather than being read.
for name in $(env | sed -n 's/^\(CONVEX_[A-Za-z0-9_]*\)=.*/\1/p'); do
  case "$name" in
    CONVEX_SELF_HOSTED_URL | CONVEX_SELF_HOSTED_ADMIN_KEY) ;;
    *) unset "$name" ;;
  esac
done
for file in .env .env.local; do
  if [ -e "$file" ]; then
    echo "deploy-functions: packages/backend/$file is in the image; it could point the Convex CLI elsewhere, so nothing was deployed" >&2
    exit 1
  fi
done

for name in CONVEX_SELF_HOSTED_URL CONVEX_SELF_HOSTED_ADMIN_KEY; do
  if [ -z "$(printenv "$name" || true)" ]; then
    echo "deploy-functions: $name is not set (install.sh generates the admin key)" >&2
    exit 1
  fi
done

# The commit being deployed, which install.sh writes beside the web app's config.
TRIODITIS_VERSION=$(cat /srv/runtime/version 2>/dev/null || true)
printf '%s\n' "$TRIODITIS_VERSION" | grep -Eqx '[0-9a-f]{40}' || TRIODITIS_VERSION=unknown
export TRIODITIS_VERSION

# Core identity (ADR 0016 of the v2 repository): with TRIODITIS_IDENTITY=core, a household
# Core signs people in, and its issuer, public token keys (data: JWKS) and Messages' restore epoch
# are required. Otherwise (a standalone install) Messages' own accounts sign people in, and the
# inert issuer and an empty key set stand in, so auth.config.ts deploys (Convex refuses one that
# names an unset variable) and every Core token is refused.
if [ "${TRIODITIS_IDENTITY:-local}" = core ]; then
  core_names='TRIODITIS_IDENTITY TRIODITIS_CORE_ISSUER TRIODITIS_CORE_JWKS TRIODITIS_CORE_STEP_JWKS
    TRIODITIS_RESTORE_EPOCH'
  # deploy/.env holds each key set as base64 JSON (a literal value: deploy/scripts/env.sh); the
  # functions take a data: URI.
  for name in TRIODITIS_CORE_JWKS TRIODITIS_CORE_STEP_JWKS; do
    value=$(printenv "$name" || true)
    case "$value" in
      '' | data:*) ;;
      *[!A-Za-z0-9+/=]*)
        echo "deploy-functions: $name isn't base64" >&2
        exit 1
        ;;
      *) export "$name=data:application/json;base64,$value" ;;
    esac
  done
else
  TRIODITIS_IDENTITY=local
  TRIODITIS_CORE_ISSUER=https://core-identity-off.invalid
  TRIODITIS_CORE_JWKS='data:application/json;base64,eyJrZXlzIjpbXX0='
  TRIODITIS_CORE_STEP_JWKS='data:application/json;base64,eyJrZXlzIjpbXX0='
  TRIODITIS_RESTORE_EPOCH=0
  export TRIODITIS_IDENTITY TRIODITIS_CORE_ISSUER TRIODITIS_CORE_JWKS TRIODITIS_CORE_STEP_JWKS TRIODITIS_RESTORE_EPOCH
  core_names='TRIODITIS_IDENTITY TRIODITIS_CORE_ISSUER TRIODITIS_CORE_JWKS TRIODITIS_CORE_STEP_JWKS
    TRIODITIS_RESTORE_EPOCH'
fi

# What the functions read. Private keys and the admin key stay out: no function needs them.
names="SITE_URL BETTER_AUTH_SECRET GATEWAY_SECRET TRIODITIS_SETUP_TOKEN TRIODITIS_NETWORKS
  BRIDGE_PUBLIC_KEY AGENT_ACCESS_PUBLIC_KEY TRIODITIS_VERSION $core_names"
# The updater's secret only while the updater is on; its calls are refused without it.
if [ "${TRIODITIS_UPDATER:-0}" = 1 ]; then names="$names UPDATER_SECRET"; fi
for name in $names; do
  if [ -z "$(printenv "$name" || true)" ]; then
    echo "deploy-functions: $name is not set" >&2
    exit 1
  fi
done
# Set in one call, as NAME=value lines on stdin, so no value is ever a process argument that
# the process list would show. printf is the shell's own, not a separate process.
for name in $names; do
  printf '%s=%s\n' "$name" "$(printenv "$name")"
done | npx convex env set --force >/dev/null
# Removed when set: with the updater off, a secret set while it was on, so nothing can act as
# it; and always, the test-stack probe switches (packages/backend/convex/lib/coreIdentity.ts'
# probeOn), so a probe a test stack turned on never survives a deploy of the bundle. Names only:
# `env get` succeeds whether or not it's set, and would print the value. A list that fails stops
# the job, rather than reading as nothing set and leaving one in place.
removed='TRIODITIS_TEST_PROBES TRIODITIS_TEST_STACK'
if [ "${TRIODITIS_UPDATER:-0}" != 1 ]; then removed="UPDATER_SECRET $removed"; fi
set_names=$(npx convex env list --names-only) || {
  echo "deploy-functions: couldn't list the backend's environment, to remove $removed" >&2
  exit 1
}
for name in $removed; do
  if printf '%s\n' "$set_names" | grep -qx "$name"; then
    npx convex env remove "$name" >/dev/null
  fi
done
echo "deploy-functions: environment set"

# Types and lint ran in CI; the bundle only ships what they checked.
npx convex deploy --typecheck disable --codegen disable
echo "deploy-functions: functions deployed"

# Then the migrations, which fix rows an older version wrote, so an upgrade needs nothing run
# by hand. Their one entry point runs them all, every deploy; run-migrations.mjs calls it on
# this backend only, and a failure stops the job and the install.
node /repo/deploy/scripts/run-migrations.mjs
