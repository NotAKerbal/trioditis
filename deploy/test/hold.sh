#!/bin/sh
# The bridge hold (deploy/.bridge-hold) and the commands around it, on a throwaway project whose
# "bridge hosts" are plain containers labelled as Compose labels a project's services:
# - `hold` takes each bridge container's restart policy away and removes it, leaves every other
#   container alone, and records the hold `active`; `hold --check` passes only then, and fails
#   once a bridge container exists again, in any state, or with no hold;
# - a hold cut off after it was written (`activating`) fails `hold --check`, and the next command
#   that takes the install's lock finishes it before anything else;
# - while it's there, `up`, `start`, `restart`, `run`, `create`, `scale`, `unpause` and `watch`
#   refuse to name a bridge host, and without names run Compose with no profile enabled, so no
#   bridge host is among what they start; `start-bridges` refuses while an update isn't installed
#   or the gateway isn't up, and leaves the hold as it was then;
# - deploy/.update (an update under way) stops every start command, held or not;
# - `config --all-profiles` resolves every service, Telegram's and the fixture's included, with
#   neither enabled, and still refuses to write a file;
# - `jwks-check` passes on a 2xx JSON key set and fails, non-zero, on anything else, printing
#   only the status.
# A stub docker (first on PATH) answers for Compose where a command would start something, and
# records how it was called.
# shellcheck disable=SC2015 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "The bridge hold"
cp "$repo/deploy/scripts/lifecycle.sh" "$root/deploy/scripts/lifecycle.sh"
mkdir -p "$root/stub"
real_docker=$(command -v docker)

# bridge <service>: a running container of this project for that service, restarting always.
bridge() {
  docker run -d --name "$project-$1" --restart always --log-driver none \
    --label "com.docker.compose.project=$project" --label "com.docker.compose.service=$1" \
    --entrypoint sleep "$tool" 3600 >/dev/null
}
bridges() {
  docker ps -a --filter "label=com.docker.compose.project=$project" --format '{{.Label "com.docker.compose.service"}}' |
    grep '^bridge-' | sort | tr '\n' ' '
}

bridge bridge-whatsapp
bridge bridge-signal
bridge postgres
docker stop "$project-bridge-signal" >/dev/null
trioditis hold --check >/dev/null 2>&1 && check fail "hold --check fails with no hold" || check ok "hold --check fails with no hold"
trioditis hold >/dev/null && check ok "hold succeeds" || check fail "hold succeeds"
[ -z "$(bridges)" ] && check ok "every bridge container is gone, the stopped one too" || check fail "every bridge container is gone ($(bridges))"
[ "$(docker inspect -f '{{.State.Running}}' "$project-postgres")" = true ] && check ok "other containers are left alone" ||
  check fail "other containers are left alone"
grep -qx 'state=active' "$root/deploy/.bridge-hold" && check ok "the hold is recorded active" || check fail "the hold is recorded active"
trioditis hold --check >/dev/null && check ok "hold --check passes" || check fail "hold --check passes"
bridge bridge-meta
docker stop "$project-bridge-meta" >/dev/null
trioditis hold --check >/dev/null 2>&1 && check fail "hold --check fails with a stopped bridge container" ||
  check ok "hold --check fails with a stopped bridge container"
trioditis hold >/dev/null && [ -z "$(bridges)" ] && check ok "hold again removes it, the hold kept" || check fail "hold again removes it"

# Cut off after step (2): the hold written as activating, a bridge container still there.
bridge bridge-slack
docker update --restart=no "$project-bridge-slack" >/dev/null
printf 'state=activating\nsince=1\n' >"$root/deploy/.bridge-hold"
trioditis hold --check >/dev/null 2>&1 && check fail "hold --check fails while activating" || check ok "hold --check fails while activating"
# Any command that takes the lock finishes it first: stop does, and changes nothing else here.
trioditis stop >/dev/null 2>&1 || true
[ -z "$(bridges)" ] && grep -qx 'state=active' "$root/deploy/.bridge-hold" &&
  check ok "the next locked command (stop) finishes the activation" || check fail "the next locked command finishes the activation ($(bridges))"
docker rm -f "$project-postgres" >/dev/null

# The start commands, against a stub docker that records how Compose was called.
cat >"$root/stub/docker" <<EOF
#!/bin/sh
case "\$1" in
  compose)
    shift
    printf 'COMPOSE_PROFILES=%s %s\n' "\${COMPOSE_PROFILES-unset}" "\$*" >>"$root/stub/log"
    case "\$*" in
      *' exec -T backend curl'*) printf '%s' "\${STUB_JWKS:-}"; exit "\${STUB_JWKS_RC:-0}" ;;
      *' ps -q gateway'*) [ -z "\${STUB_GATEWAY:-}" ] || echo stub-gateway ;;
      *' config --services'*) [ -z "\${STUB_CONFIG_FAIL:-}" ] || exit 1; printf 'gateway\nbridge-whatsapp\n' ;;
    esac
    exit 0
    ;;
  ps) [ -z "\${STUB_PS_FAIL:-}" ] || exit 125; exec "$real_docker" "\$@" ;;
  inspect) case "\$*" in *stub-gateway*) echo running/healthy; exit 0 ;; esac; exec "$real_docker" "\$@" ;;
  *) exec "$real_docker" "\$@" ;;
esac
EOF
chmod +x "$root/stub/docker"
stubbed() { PATH="$root/stub:$PATH" "$root/deploy/trioditis" "$@"; }
: >"$root/stub/log"
for command in "up -d bridge-whatsapp" "start bridge-signal" "restart bridge-whatsapp" "run --rm bridge-whatsapp sh" \
  "create bridge-meta" "scale bridge-whatsapp=1" "unpause bridge-whatsapp" "watch bridge-whatsapp" "up -d --scale bridge-x=1"; do
  # shellcheck disable=SC2086 # the command's words
  stubbed $command >/dev/null 2>&1 && check fail "held: $command is refused" || check ok "held: $command is refused"
done
[ ! -s "$root/stub/log" ] && check ok "and none of them reached Compose" || check fail "and none of them reached Compose ($(cat "$root/stub/log"))"
stubbed up -d >/dev/null 2>&1
stubbed restart gateway >/dev/null 2>&1
[ "$(cat "$root/stub/log")" = "$(printf 'COMPOSE_PROFILES= --env-file %s -p %s up -d\nCOMPOSE_PROFILES= --env-file %s -p %s restart gateway' \
  "$root/deploy/.env" "$project" "$root/deploy/.env" "$project")" ] &&
  check ok "held: an unnamed up, and a named non-bridge service, run with no profile enabled" ||
  check fail "held: an unnamed up runs with no profile enabled ($(cat "$root/stub/log"))"
: >"$root/stub/log"
stubbed start-bridges >/dev/null 2>&1 && check fail "start-bridges refuses while the gateway isn't up" ||
  check ok "start-bridges refuses while the gateway isn't up"
grep -qx 'state=active' "$root/deploy/.bridge-hold" && check ok "and keeps the hold" || check fail "and keeps the hold"
STUB_GATEWAY=1 STUB_CONFIG_FAIL=1 stubbed start-bridges >/dev/null 2>&1 &&
  check fail "start-bridges fails when it can't read which bridges are enabled" ||
  { grep -qx 'state=active' "$root/deploy/.bridge-hold" && check ok "start-bridges fails when it can't read which bridges are enabled, keeping the hold" ||
    check fail "start-bridges keeps the hold when it can't read which bridges are enabled"; }
# Docker's inventory failing is never an empty one: neither hold --check nor hold can pass on it.
printf 'state=active\nsince=1\n' >"$root/deploy/.bridge-hold"
STUB_PS_FAIL=1 stubbed hold --check >/dev/null 2>&1 && check fail "hold --check fails when Docker can't list the containers" ||
  check ok "hold --check fails when Docker can't list the containers"
STUB_PS_FAIL=1 stubbed hold >/dev/null 2>&1 && check fail "hold fails when Docker can't list the containers" ||
  check ok "hold fails when Docker can't list the containers"
printf 'state=activating\nsince=1\n' >"$root/deploy/.bridge-hold"
STUB_PS_FAIL=1 stubbed hold >/dev/null 2>&1 || true
grep -qx 'state=activating' "$root/deploy/.bridge-hold" && check ok "and doesn't record the hold active then" ||
  check fail "and doesn't record the hold active then"
trioditis hold >/dev/null
printf 'from=a\nto=b\nphase=installing\n' >"$root/deploy/.update"
stubbed start-bridges >/dev/null 2>&1 && check fail "start-bridges refuses while an update isn't installed" ||
  check ok "start-bridges refuses while an update isn't installed"
rm -f "$root/deploy/.bridge-hold"
: >"$root/stub/log"
for command in "up -d" "start" "restart gateway" "run --rm functions" "create" "scale gateway=1" "unpause" "watch"; do
  # shellcheck disable=SC2086
  stubbed $command >/dev/null 2>&1 && check fail "under an update: $command is refused" || check ok "under an update: $command is refused"
done
[ ! -s "$root/stub/log" ] && check ok "and none of them reached Compose" || check fail "and none of them reached Compose ($(cat "$root/stub/log"))"
rm -f "$root/deploy/.update"
stubbed up -d >/dev/null 2>&1
[ "$(cat "$root/stub/log")" = "$(printf 'COMPOSE_PROFILES=unset --env-file %s -p %s up -d' "$root/deploy/.env" "$project")" ] &&
  check ok "with neither, up runs as it always did (the install's own profiles)" || check fail "with neither, up runs as it always did ($(cat "$root/stub/log"))"

# jwks-check, the backend's answers stubbed.
# Key sets as Better Auth serves them (RS256, which the backend's auth provider checks), and others.
jwk() {
  docker run --rm --network none --log-driver none "$node_image" node -e "
    const { generateKeyPairSync } = require('node:crypto')
    const [type, opts] = JSON.parse(process.argv[1])
    console.log(JSON.stringify(generateKeyPairSync(type, opts).publicKey.export({ format: 'jwk' })))" "$1"
}
rsa=$(jwk '["rsa",{"modulusLength":2048}]')
rsa_short=$(jwk '["rsa",{"modulusLength":1024}]')
x25519=$(jwk '["x25519",{}]')
p256=$(jwk '["ec",{"namedCurve":"P-256"}]')
out=$(STUB_JWKS="{\"keys\":[$(printf '%s' "$rsa" | sed 's/^{/{"alg":"RS256","kid":"a",/')]}
200" stubbed jwks-check 2>&1) && check ok "jwks-check passes on a 200 RS256 key set" || check fail "jwks-check passes on a 200 RS256 key set ($out)"
# One good key beside one the backend can't read: it reads the whole set, so this fails, either way round.
good=$(printf '%s' "$rsa" | sed 's/^{/{"alg":"RS256","kid":"a",/')
odd=$(printf '%s' "$rsa" | sed 's/"e":"[^"]*"/"e":"AQF"/; s/^{/{"kid":"b",/')
for set in "$good,$odd" "$odd,$good"; do
  out=$(STUB_JWKS="{\"keys\":[$set]}
200" TRIODITIS_JWKS_TRIES=1 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a good key beside one the backend can't read" ||
    check ok "jwks-check fails on a good key beside one the backend can't read"
done
# A key the backend can't name (no kid, or one that isn't a string), alone or beside a good one.
nokid=$(printf '%s' "$rsa" | sed 's/^{/{"alg":"RS256",/')
numkid=$(printf '%s' "$rsa" | sed 's/^{/{"kid":7,/')
for set in "$nokid" "$good,$numkid"; do
  out=$(STUB_JWKS="{\"keys\":[$set]}
200" TRIODITIS_JWKS_TRIES=1 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a key without a string kid" ||
    check ok "jwks-check fails on a key without a string kid"
done
# The same modulus with an exponent no public key has (RFC 8017: odd, from 3 to n - 1).
rsa_n=$(printf '%s' "$rsa" | sed 's/.*"n":"\([^"]*\)".*/\1/')
for case in "x25519:$x25519" "P-256:$p256" "1024-bit RSA:$rsa_short" 'RSA with a broken modulus:{"kty":"RSA","n":"!!","e":"AQAB"}' \
  "RSA with a zero exponent:{\"kty\":\"RSA\",\"n\":\"$rsa_n\",\"e\":\"AA\"}" "RSA with exponent 1:{\"kty\":\"RSA\",\"n\":\"$rsa_n\",\"e\":\"AQ\"}" \
  "RSA with an even exponent:{\"kty\":\"RSA\",\"n\":\"$rsa_n\",\"e\":\"AQAA\"}" \
  "RSA with a 34-bit exponent:{\"kty\":\"RSA\",\"n\":\"$rsa_n\",\"e\":\"AgAAAAE\"}" \
  "RSA with stray bits in its exponent (AQF, read as 257):{\"kty\":\"RSA\",\"n\":\"$rsa_n\",\"e\":\"AQF\"}" \
  "RSA for another algorithm:$(printf '%s' "$rsa" | sed 's/^{/{"alg":"PS256",/')"; do
  # Each with a kid, so it's the key itself that fails, not a missing ID.
  key=$(printf '%s' "${case#*:}" | sed 's/^{/{"kid":"x",/')
  out=$(STUB_JWKS="{\"keys\":[$key]}
200" TRIODITIS_JWKS_TRIES=1 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a ${case%%:*} key the backend can't check with" ||
    check ok "jwks-check fails on a ${case%%:*} key the backend can't check with"
done
out=$(STUB_JWKS='{"keys":[{"kty":"OKP",}]}
200' TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails on JSON that doesn't parse" ||
  check ok "jwks-check fails on JSON that doesn't parse"
out=$(STUB_JWKS='{"keys":[{"kty":"RSA","kid":"no-material"}]}
200' TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a key with no key material" ||
  check ok "jwks-check fails on a key with no key material"
echo "$out" | grep -q '"keys"' && check fail "jwks-check prints only the status" || check ok "jwks-check prints only the status"
out=$(STUB_JWKS='<html>maintenance</html>
503' TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a 503" ||
  { echo "$out" | grep -q 'HTTP 503' && check ok "jwks-check fails on a 503, saying so" || check fail "jwks-check fails on a 503, saying so ($out)"; }
out=$(STUB_JWKS='{"error":"x"}
200' TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a 200 without a key set" ||
  check ok "jwks-check fails on a 200 without a key set"
out=$(STUB_JWKS='' TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails when the backend can't be asked" ||
  check ok "jwks-check fails when the backend can't be asked"
out=$(STUB_JWKS='{"keys":[{"kty":"OKP","x":"ab
200' STUB_JWKS_RC=18 TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a body cut short (curl exit 18)" ||
  check ok "jwks-check fails on a body cut short (curl exit 18)"
out=$(STUB_JWKS='{"keys":[{"kty":"OKP"
200' TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails on a body that isn't whole JSON" ||
  check ok "jwks-check fails on a body that isn't whole JSON"
out=$(STUB_JWKS='{"keys":[]}
200' TRIODITIS_JWKS_TRIES=2 stubbed jwks-check 2>&1) && check fail "jwks-check fails on an empty key set" ||
  check ok "jwks-check fails on an empty key set"

# A record isn't written until its directory is flushed: with that flush failing, marker_write
# fails, so nothing goes on on the strength of it.
mkdir -p "$root/nosync"
printf '#!/bin/sh\nfor a; do [ -d "$a" ] && exit 1; done\nexit 0\n' >"$root/nosync/sync"
chmod +x "$root/nosync/sync"
(PATH="$root/nosync:$PATH" here="$root/deploy" project="$project" sh -c '. "$1"; marker_write "$2" x' sh \
  "$root/deploy/scripts/lifecycle.sh" "$root/deploy/.probe") && check fail "marker_write fails when its directory can't be flushed" ||
  check ok "marker_write fails when its directory can't be flushed"

# config --all-profiles, with real Compose: every service, enabled or not.
services=$(trioditis config --services | sort | tr '\n' ' ')
all=$(trioditis config --all-profiles --services | sort | tr '\n' ' ')
case "$services" in *bridge-telegram* | *bridge-fixture*) check fail "plain config leaves out disabled profiles ($services)" ;; *) check ok "plain config leaves out disabled profiles" ;; esac
case "$all" in *bridge-telegram*bridge-whatsapp*) check ok "config --all-profiles lists Telegram's bridge with Telegram off" ;; *) check fail "config --all-profiles lists Telegram's bridge ($all)" ;; esac
case "$all" in *bridge-fixture*) check ok "and the fixture's" ;; *) check fail "and the fixture's ($all)" ;; esac
trioditis config --all-profiles --format json | node -e 'let t="";process.stdin.on("data",d=>t+=d).on("end",()=>process.exit(Object.keys(JSON.parse(t).services).includes("bridge-telegram")?0:1))' &&
  check ok "and its JSON form" || check fail "and its JSON form"
trioditis config --all-profiles -o "$root/out.yml" >/dev/null 2>&1 && check fail "config --all-profiles still writes no file" ||
  { [ ! -e "$root/out.yml" ] && check ok "config --all-profiles still writes no file" || check fail "config --all-profiles still writes no file"; }

finish
