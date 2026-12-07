#!/bin/sh
# deploy/trioditis's Core identity commands (ADR 0016 of the v2 repository, §3 and §5), which a
# Trioditis install's project.sh runs: `core-auth-check` (Core's probe token on stdin, checked by
# the backend's coreIdentity.probe), `admin-call` (a function with the admin key, its arguments on
# stdin) and `epoch-sync` (the running backend's restore epoch set to deploy/.env's). A stub docker
# runs the command `compose exec -T backend` would run in the backend's container here, with a stub
# curl that records how it was called: neither a token nor the admin key is ever an argument, and
# the answers are read as they come. And backups never hold the restore epoch.
# shellcheck disable=SC2015 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "Core identity commands"
cp "$repo/deploy/scripts/lifecycle.sh" "$root/deploy/scripts/lifecycle.sh"
stub="$root/stub"
mkdir -p "$stub/bin"
cat >"$stub/bin/docker" <<STUB
#!/bin/sh
echo "docker \$*" >>"$stub/argv"
[ "\$1" = compose ] || exit 0
# compose … exec -T backend <command…>: the command, run here.
while [ \$# -gt 0 ] && [ "\$1" != backend ]; do shift; done
shift
exec "\$@"
STUB
cat >"$stub/bin/curl" <<STUB
#!/bin/sh
echo "curl \$*" >>"$stub/argv"
config=''
url=''
while [ \$# -gt 0 ]; do
  case "\$1" in
    -K) config=\$2; shift ;;
    http://*) url=\$1 ;;
  esac
  shift
done
cat "\$config" >"$stub/config"
cat >"$stub/body"
echo "\$url" >"$stub/url"
printf '%s' "\${STUB_ANSWER:-}"
exit "\${STUB_RC:-0}"
STUB
chmod 755 "$stub/bin/docker" "$stub/bin/curl"
PATH="$stub/bin:$PATH"
export PATH
admin_key=$(sed -n 's/^CONVEX_ADMIN_KEY=//p' "$root/deploy/.env")
token=eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJwcm9iZSJ9.c2ln-_x
args_clean() { ! grep -qF "$1" "$stub/argv"; }

# core-auth-check: only in core mode.
out=$(printf '%s\n' "$token" | trioditis core-auth-check 2>&1) && check fail "core-auth-check refuses without core mode" ||
  { echo "$out" | grep -q 'TRIODITIS_IDENTITY=core' && check ok "core-auth-check refuses without core mode" || check fail "core-auth-check refuses without core mode ($out)"; }
printf 'TRIODITIS_IDENTITY=core\nTRIODITIS_CORE_ISSUER=https://home.example.com\nTRIODITIS_RESTORE_EPOCH=4\n' >>"$root/deploy/.env"
out=$(printf '%s\n' "$token" | STUB_ANSWER='{"status":"success","value":{"issuer":"https://home.example.com","rep":4,"tokenRep":4},"logLines":[]}' trioditis core-auth-check) &&
  echo "$out" | grep -qF 'issuer https://home.example.com; epoch: Messages 4, Core 4' &&
  check ok "core-auth-check passes on the probe's success, saying the issuer and epochs" || check fail "core-auth-check passes on the probe's success ($out)"
[ "$(cat "$stub/url")" = http://localhost:3210/api/query ] && grep -qx "header = \"Authorization: Bearer $token\"" "$stub/config" &&
  grep -qF "\"path\":\"coreIdentity:probe\",\"args\":{\"token\":\"$token\"}" "$stub/body" &&
  check ok "the token is the bearer and the argument" || check fail "the token is the bearer and the argument"
args_clean "$token" && check ok "the token is never an argument" || check fail "the token is never an argument"
echo "$out" | grep -qF "$token" && check fail "nothing prints the token" || check ok "nothing prints the token"
out=$(printf '%s\n' "$token" | STUB_ANSWER='{"status":"error","errorMessage":"x","errorData":{"code":"probeRefused","reason":"not a probe"}}' STUB_RC=22 trioditis core-auth-check 2>&1) &&
  check fail "core-auth-check fails on a refusal" ||
  { echo "$out" | grep -q 'not a probe' && check ok "core-auth-check fails on a refusal, with its reason" || check fail "core-auth-check fails on a refusal ($out)"; }
out=$(printf '' | trioditis core-auth-check 2>&1) && check fail "core-auth-check wants a token" || check ok "core-auth-check wants a token"
out=$(printf 'a b\n' | trioditis core-auth-check 2>&1) && check fail "core-auth-check refuses a token with a space" || check ok "core-auth-check refuses a token with a space"

# admin-call.
out=$(printf '{"rep":5}' | STUB_ANSWER='{"status":"success","value":{"phase":null}}' trioditis admin-call mutation restore:afterRestore) &&
  [ "$out" = '{"status":"success","value":{"phase":null}}' ] && check ok "admin-call prints the answer" || check fail "admin-call prints the answer ($out)"
[ "$(cat "$stub/url")" = http://localhost:3210/api/mutation ] && grep -qx "header = \"Authorization: Convex $admin_key\"" "$stub/config" &&
  [ "$(cat "$stub/body")" = '{"path":"restore:afterRestore","args":{"rep":5},"format":"json"}' ] &&
  check ok "admin-call sends the path and arguments with the admin key" || check fail "admin-call sends the path and arguments with the admin key"
args_clean "$admin_key" && check ok "the admin key is never an argument" || check fail "the admin key is never an argument"
printf '' | STUB_ANSWER='{"status":"success","value":4}' trioditis admin-call query coreIdentity:epoch >/dev/null &&
  grep -qF '"args":{}' "$stub/body" && check ok "admin-call's arguments default to none" || check fail "admin-call's arguments default to none"
printf '{}' | STUB_ANSWER='{"status":"error","errorMessage":"no"}' STUB_RC=22 trioditis admin-call query x:y >/dev/null 2>&1 &&
  check fail "admin-call fails on an error" || check ok "admin-call fails on an error"
for bad in 'query a;b' 'action x:y' 'query'; do
  # shellcheck disable=SC2086 # the words are the arguments
  printf '{}' | trioditis admin-call $bad >/dev/null 2>&1 && check fail "admin-call refuses '$bad'" || check ok "admin-call refuses '$bad'"
done

# epoch-sync.
out=$(STUB_ANSWER='' trioditis epoch-sync) && echo "$out" | grep -q 'epoch is 4' &&
  [ "$(cat "$stub/url")" = http://localhost:3210/api/update_environment_variables ] &&
  [ "$(cat "$stub/body")" = '{"changes":[{"name":"TRIODITIS_RESTORE_EPOCH","value":"4"}]}' ] &&
  check ok "epoch-sync sets the backend's epoch to deploy/.env's" || check fail "epoch-sync sets the backend's epoch ($out)"
STUB_RC=22 trioditis epoch-sync >/dev/null 2>&1 && check fail "epoch-sync fails when the backend refuses" || check ok "epoch-sync fails when the backend refuses"
sed -i 's/^TRIODITIS_RESTORE_EPOCH=.*/TRIODITIS_RESTORE_EPOCH=0/' "$root/deploy/.env"
trioditis epoch-sync >/dev/null 2>&1 && check fail "epoch-sync refuses an epoch that isn't one" || check ok "epoch-sync refuses an epoch that isn't one"

# What a backup keeps: the identity settings, never the restore epoch (env-names, and the backup's
# own leaving out of it beside the private keys).
for name in TRIODITIS_IDENTITY TRIODITIS_CORE_ISSUER TRIODITIS_CORE_JWKS TRIODITIS_CORE_STEP_JWKS; do
  grep -qx "$name" "$repo/deploy/install/env-names" && check ok "env-names lists $name" || check fail "env-names lists $name"
done
grep -qx TRIODITIS_RESTORE_EPOCH "$repo/deploy/install/env-names" && check fail "env-names never lists the restore epoch" ||
  check ok "env-names never lists the restore epoch"
grep -q 'BACKUP_KEY | TRIODITIS_RESTORE_EPOCH) continue' "$repo/deploy/trioditis" && check ok "backup leaves the restore epoch out" ||
  check fail "backup leaves the restore epoch out"

finish
