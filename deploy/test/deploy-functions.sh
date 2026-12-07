#!/bin/sh
# deploy/scripts/deploy-functions.sh's environment step, with a stand-in Convex CLI: what it sets,
# and what it removes. Above all, a test stack's probe switches (TRIODITIS_TEST_PROBES,
# TRIODITIS_TEST_STACK; packages/backend/convex/lib/coreIdentity.ts' probeOn) never survive a
# normal deploy, whether a backend had them set before or the job's own environment has them.
# Runs the script in a throwaway container (it works in /repo, as the functions image does), with
# nothing of an install.
set -eu
repo=$(cd "$(dirname "$0")/../.." && pwd)
tool=alpine/socat:1.8.0.3@sha256:beb4a68d9e4fe6b0f21ea774a0fde6c31f580dde6368939ed70100c5385b015e
test_name=deploy-functions
failures=0
check() {
  if [ "$1" = ok ]; then echo "  ok: $2"; else echo "  FAILED: $2" >&2 && failures=$((failures + 1)); fi
}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
echo "$test_name"

# The stand-in CLI: `env list --names-only` answers $state/names; every other call is noted in
# $state/calls, `env set` with the names it was given (never their values).
mkdir -p "$work/bin"
cat >"$work/bin/npx" <<'EOF'
#!/bin/sh
state=/state
shift # convex
case "$1 $2" in
  'env list') [ -f "$state/list-fails" ] && exit 1; cat "$state/names" ;;
  'env set')
    input=$(cat)
    echo "set $(printf '%s\n' "$input" | sed 's/=.*//' | tr '\n' ' ')" >>"$state/calls"
    # Only the key sets' form, never a value.
    printf '%s\n' "$input" | sed -n 's/^\(TRIODITIS_CORE_[A-Z_]*JWKS\)=data:application\/json;base64,.*/\1 uri/p' >>"$state/calls"
    ;;
  'env remove') echo "remove $3" >>"$state/calls" ;;
  *) echo "$1" >>"$state/calls" ;;
esac
EOF
printf '#!/bin/sh\nexit 0\n' >"$work/bin/node"
chmod 755 "$work/bin/npx" "$work/bin/node"

# One run: $1 the names the backend has set, $2 extra settings for the job. Echoes its status.
run() {
  rm -rf "$work/state" "$work/backend"
  mkdir -p "$work/state" "$work/backend"
  printf '%s\n' $1 >"$work/state/names"
  [ "${3:-}" != list-fails ] || : >"$work/state/list-fails"
  chmod -R a+rwX "$work/state"
  # shellcheck disable=SC2086
  docker run --rm --log-driver none --entrypoint sh \
    -v "$work/bin:/fakebin:ro" -v "$work/state:/state" -v "$work/backend:/repo/packages/backend:ro" \
    -v "$repo/deploy/scripts:/repo/deploy/scripts:ro" \
    -e PATH=/fakebin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    -e CONVEX_SELF_HOSTED_URL=http://backend:3210 -e CONVEX_SELF_HOSTED_ADMIN_KEY=test-admin-key \
    -e SITE_URL=http://127.0.0.1:1 -e BETTER_AUTH_SECRET=s -e GATEWAY_SECRET=s -e TRIODITIS_SETUP_TOKEN=s \
    -e TRIODITIS_NETWORKS=whatsapp -e BRIDGE_PUBLIC_KEY=k -e AGENT_ACCESS_PUBLIC_KEY=k $2 \
    "$tool" /repo/deploy/scripts/deploy-functions.sh >/dev/null 2>&1 && echo 0 || echo 1
}
calls() { cat "$work/state/calls" 2>/dev/null || true; }
has() { calls | grep -qx "$1"; }
before() { calls | grep -nx "$1" | head -1 | cut -d: -f1; }

# A backend a test stack used (both switches set), deployed by the bundle as a standalone install.
status=$(run 'SITE_URL TRIODITIS_TEST_PROBES TRIODITIS_TEST_STACK UPDATER_SECRET' '')
[ "$status" = 0 ] && check ok "a normal deploy succeeds" || check fail "a normal deploy succeeds"
has 'remove TRIODITIS_TEST_PROBES' && check ok "it removes TRIODITIS_TEST_PROBES" || check fail "it removes TRIODITIS_TEST_PROBES"
has 'remove TRIODITIS_TEST_STACK' && check ok "it removes TRIODITIS_TEST_STACK" || check fail "it removes TRIODITIS_TEST_STACK"
has 'remove UPDATER_SECRET' && check ok "it still removes UPDATER_SECRET with the updater off" || check fail "it still removes UPDATER_SECRET with the updater off"
calls | grep '^set ' | grep -q 'TRIODITIS_TEST_' && check fail "it never sets a probe switch" || check ok "it never sets a probe switch"
a=$(before 'remove TRIODITIS_TEST_PROBES')
b=$(before deploy)
[ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ] && check ok "the switches are gone before the functions deploy" ||
  check fail "the switches are gone before the functions deploy"

# Core mode, with the switches in the job's own environment too (as a test stack's .env would
# give them): still removed, never passed on.
core="-e TRIODITIS_IDENTITY=core -e TRIODITIS_CORE_ISSUER=http://localhost:1 -e TRIODITIS_CORE_JWKS=d -e TRIODITIS_CORE_STEP_JWKS=d -e TRIODITIS_RESTORE_EPOCH=1 -e TRIODITIS_TEST_PROBES=step,stall-expiry -e TRIODITIS_TEST_STACK=1"
status=$(run 'TRIODITIS_TEST_PROBES TRIODITIS_TEST_STACK' "$core")
[ "$status" = 0 ] && has 'remove TRIODITIS_TEST_PROBES' && has 'remove TRIODITIS_TEST_STACK' &&
  ! calls | grep '^set ' | grep -q 'TRIODITIS_TEST_' && check ok "in Core mode too, from the job's environment" ||
  check fail "in Core mode too, from the job's environment"

# The key sets as deploy/.env holds them (base64 JSON, a literal value) reach the functions as
# data: URIs; a data: URI as a test stack sets it passes as it is; anything else stops the job.
status=$(run '' "-e TRIODITIS_IDENTITY=core -e TRIODITIS_CORE_ISSUER=https://home.example.com -e TRIODITIS_CORE_JWKS=eyJrZXlzIjpbXX0= -e TRIODITIS_CORE_STEP_JWKS=data:application/json;base64,eyJrZXlzIjpbXX0= -e TRIODITIS_RESTORE_EPOCH=3")
[ "$status" = 0 ] && has 'TRIODITIS_CORE_JWKS uri' && has 'TRIODITIS_CORE_STEP_JWKS uri' &&
  check ok "Core's key sets reach the functions as data: URIs" || check fail "Core's key sets reach the functions as data: URIs"
status=$(run '' "-e TRIODITIS_IDENTITY=core -e TRIODITIS_CORE_ISSUER=https://home.example.com -e TRIODITIS_CORE_JWKS=not;base64 -e TRIODITIS_CORE_STEP_JWKS=eyJ9 -e TRIODITIS_RESTORE_EPOCH=3")
[ "$status" = 1 ] && ! has deploy && check ok "a key set that isn't base64 stops the job" || check fail "a key set that isn't base64 stops the job"

# Nothing set: nothing removed.
run 'SITE_URL' '' >/dev/null
calls | grep -q '^remove ' && check fail "nothing to remove, nothing removed" || check ok "nothing to remove, nothing removed"

# The list fails: the job stops before deploying anything.
status=$(run 'TRIODITIS_TEST_PROBES' '' list-fails)
[ "$status" = 1 ] && ! has deploy && check ok "a list that fails stops the deploy" || check fail "a list that fails stops the deploy"

if [ "$failures" = 0 ]; then echo "PASS: $test_name"; else echo "FAIL: $test_name ($failures failed)" >&2; fi
[ "$failures" = 0 ]
