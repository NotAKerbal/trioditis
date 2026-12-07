#!/bin/sh
# install.sh's options for a server another one manages (--edge-network, --proxy-address,
# --frame-ancestors, --prepare-only, --images-from, --update-backup), against a stub docker that
# records every call and stops the install at its first `docker compose` (just after the runtime
# files are written), so nothing is built or started:
# - --prepare-only makes no Docker call at all, even with Docker failing every call, and writes
#   the edge settings, every secret, both key pairs and the runtime files, but no admin key and
#   no edge subnet; run again, it keeps every secret;
# - the run that starts it reads the edge network's subnets then and trusts them with
#   --trusted-proxies, and stops, before building anything, when that network doesn't exist;
# - each option refuses what it can't take, before anything is saved;
# - an update under way (deploy/.update) stops a plain run before anything is built; a restore
#   (deploy/.restore-settle) and the update's own run (--update-backup, every record agreeing)
#   get past it, and one record disagreeing stops it;
# - --images-from tags each image :local, checked against --image-ids first, and builds nothing;
#   one missing or different image refuses with nothing tagged;
# - --prepare-only --no-runtime writes the settings but leaves deploy/runtime/ exactly as it was
#   (or absent), still with no Docker call; the run that starts the server then writes it; and
#   --no-runtime without --prepare-only is refused before anything is saved;
# - a standalone install with none of the new options writes the same settings and makes the
#   same Docker calls as the installer before them (518aa588), but for its key pairs, which come
#   from deploy/scripts/gen-keys.sh now, not a container.
# TRIODITIS_INSTALLER=<path> tests another install.sh.
# shellcheck disable=SC2015 # `cond && check ok || check fail`: check ok always succeeds
set -eu
repo=$(cd "$(dirname "$0")/../.." && pwd)
installer=${TRIODITIS_INSTALLER:-$repo/deploy/install/install.sh}
test_name="install.sh behind another server's edge"
failures=0
check() {
  if [ "$1" = ok ]; then echo "  ok: $2"; else echo "  FAILED: $2" >&2 && failures=$((failures + 1)); fi
}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"
echo "$test_name"

# checkout [<installer>] [<scripts dir>]: a checkout with an installer and the compose files.
checkout() {
  rm -rf "$work/checkout"
  mkdir -p "$work/checkout/deploy/install"
  cp "${1:-$installer}" "$work/checkout/deploy/install/install.sh"
  cp "$repo/deploy/install/build-images.sh" "$work/checkout/deploy/install/build-images.sh"
  cp -r "$repo/deploy/compose" "$work/checkout/deploy/compose"
  cp -r "${2:-$repo/deploy/scripts}" "$work/checkout/deploy/scripts"
  cp -r "$repo/deploy/updater" "$work/checkout/deploy/updater"
  cp "${3:-$repo/deploy/install/env-names}" "$work/checkout/deploy/install/env-names"
}
cat >"$work/bin/systemctl" <<'EOF'
#!/bin/sh
exit 0
EOF
# The stub: every call goes to $STUB_LOG. With STUB_FAIL=1 every call fails. The edge network
# $STUB_EDGE exists, with two subnets; images are name:tag=id lines in $STUB_IMAGES.
cat >"$work/bin/docker" <<'EOF'
#!/bin/sh
echo "docker $*" >>"$STUB_LOG"
[ "${STUB_FAIL:-0}" = 0 ] || exit 1
case "$1" in
  info)
    case "${3:-}" in
      *ServerVersion*) echo 29.1.3 ;;
      *) [ "${2:-}" != --format ] || echo /var/lib/docker ;;
    esac
    ;;
  build | ps) ;;
  run)
    # The installer before gen-keys.sh made its key pairs in a container.
    for name in BRIDGE AGENT_ACCESS BRIDGE_SIGNING; do printf '%s_PUBLIC_KEY=stub-public\n%s_PRIVATE_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n' "$name" "$name"; done
    ;;
  network)
    for last; do :; done
    [ "$2" = inspect ] && [ "$last" = "${STUB_EDGE:-}" ] && echo '172.30.0.0/16 fd00:1::/64 ' && exit 0
    exit 1
    ;;
  image)
    for last; do :; done
    id=$(sed -n "s|^$last=||p" "$STUB_IMAGES" 2>/dev/null | tail -1)
    [ -n "$id" ] && echo "$id" && exit 0
    exit 1
    ;;
  tag)
    id=$(sed -n "s|^$2=||p" "$STUB_IMAGES" | tail -1)
    echo "$3=$id" >>"$STUB_IMAGES"
    ;;
  compose)
    [ "${2:-}" != version ] || exit 0
    echo "stub: stopping at docker compose" >&2
    exit 1
    ;;
  *) exit 1 ;;
esac
EOF
chmod +x "$work/bin/docker" "$work/bin/systemctl"
log="$work/docker.log"
install() {
  : >"$log"
  if PATH="$work/bin:$PATH" STUB_LOG="$log" STUB_IMAGES="$work/images" XDG_CONFIG_HOME="$work/config" \
    bash "$work/checkout/deploy/install/install.sh" "$@" >"$work/out" 2>&1; then status=0; else status=$?; fi
  return "$status"
}
value() { sed -n "s/^$1=//p" "$work/checkout/deploy/.env"; }
edge_options="--public-url https://chat.example.com --edge-network apps-chat --trusted-proxies 192.168.0.10/32 --proxy-address 192.168.0.10 --no-updater --no-setup-link"

# --prepare-only, with every Docker call failing (and recorded).
checkout
# shellcheck disable=SC2086 # the options' words
TRIODITIS_PROJECT=edge-test STUB_FAIL=1 install --prepare-only $edge_options --frame-ancestors https://home.example.com,https://x.example.com:8443 &&
  check ok "--prepare-only succeeds with Docker failing" || { check fail "--prepare-only succeeds with Docker failing"; cat "$work/out" >&2; }
[ ! -s "$log" ] && check ok "and makes no Docker call at all" || check fail "and makes no Docker call at all ($(cat "$log"))"
[ "$(value COMPOSE_PROJECT_NAME)" = edge-test ] && [ "$(value INSTALL_EDGE_NETWORK)" = apps-chat ] &&
  [ "$(value INSTALL_PROXY_ADDRESS)" = 192.168.0.10 ] && [ "$(value PUBLIC_URL)" = https://chat.example.com ] &&
  [ "$(value COMPOSE_FILE)" = compose.yml:compose.edge.yml:compose.proxyaddr.yml ] &&
  [ "$(value INSTALL_FRAME_ANCESTORS)" = 'https://home.example.com https://x.example.com:8443' ] &&
  check ok "it writes the project, edge, proxy and framing settings" || check fail "it writes the project, edge, proxy and framing settings ($(grep -E '^(COMPOSE_FILE|INSTALL_)' "$work/checkout/deploy/.env" | tr '\n' ' '))"
[ "$(value CADDY_TRUSTED_PROXIES)" = 192.168.0.10/32 ] && [ -z "$(value CONVEX_ADMIN_KEY)" ] &&
  check ok "no edge subnet and no admin key yet (both need Docker)" || check fail "no edge subnet and no admin key yet ($(value CADDY_TRUSTED_PROXIES))"
missing=''
for name in POSTGRES_PASSWORD CONVEX_INSTANCE_SECRET BETTER_AUTH_SECRET GATEWAY_SECRET TRIODITIS_INTERNAL_TOKEN LOGIN_BROWSER_TOKEN \
  TRIODITIS_SETUP_TOKEN BACKUP_KEY BRIDGE_PUBLIC_KEY BRIDGE_PRIVATE_KEY AGENT_ACCESS_PUBLIC_KEY AGENT_ACCESS_PRIVATE_KEY; do
  [ -n "$(value "$name")" ] || missing="$missing $name"
done
[ -z "$missing" ] && check ok "every secret and both key pairs are made" || check fail "every secret and both key pairs are made (missing:$missing)"
. "$repo/deploy/scripts/env.sh"
env_check <"$work/checkout/deploy/.env" >/dev/null && check ok "deploy/.env is in the one form" || check fail "deploy/.env is in the one form"
grep -q '"convexUrl": "https://chat.example.com/convex"' "$work/checkout/deploy/runtime/config.json" &&
  check ok "and the runtime files are written" || check fail "and the runtime files are written"
cp "$work/checkout/deploy/.env" "$work/env.first"
# shellcheck disable=SC2086
STUB_FAIL=1 install --prepare-only $edge_options || true
same=1
for name in POSTGRES_PASSWORD CONVEX_INSTANCE_SECRET BETTER_AUTH_SECRET BACKUP_KEY BRIDGE_PRIVATE_KEY AGENT_ACCESS_PRIVATE_KEY TRIODITIS_SETUP_TOKEN; do
  [ "$(value "$name")" = "$(sed -n "s/^$name=//p" "$work/env.first")" ] || same=0
done
[ "$same" = 1 ] && [ ! -s "$log" ] && check ok "run again, it keeps every secret, still without Docker" || check fail "run again, it keeps every secret"
[ "$(value INSTALL_FRAME_ANCESTORS)" = 'https://home.example.com https://x.example.com:8443' ] &&
  check ok "and the options it was given before" || check fail "and the options it was given before"

# --prepare-only --no-runtime: another address prepared while the server (serving deploy/runtime)
# still runs leaves deploy/runtime exactly as it was: no file in it is written again, even with
# the same contents (deploy/runtime/version is this same commit's).
cp -a "$work/checkout/deploy/runtime" "$work/runtime.before"
touch "$work/before-prepare"
sleep 1
# shellcheck disable=SC2086
STUB_FAIL=1 install --prepare-only --no-runtime $(echo "$edge_options" | sed 's|https://chat.example.com|https://moved.example.com|') &&
  [ ! -s "$log" ] && [ "$(value PUBLIC_URL)" = https://moved.example.com ] && diff -r "$work/runtime.before" "$work/checkout/deploy/runtime" >/dev/null &&
  newer=$(find "$work/checkout/deploy/runtime" -newer "$work/before-prepare") && [ -z "$newer" ] &&
  check ok "--prepare-only --no-runtime saves another address, leaving deploy/runtime as it was, with no Docker call" ||
  check fail "--prepare-only --no-runtime leaves deploy/runtime as it was ($(tail -1 "$work/out"); $(cat "$log"))"
rm -rf "$work/runtime.before" "$work/before-prepare"
# The run that starts it, with no options but the setup link's: everything it needs is the
# prepared settings (the new address, the edge, the proxy), and it writes deploy/runtime from them.
STUB_EDGE=apps-chat install --no-setup-link || true
grep -q '"convexUrl": "https://moved.example.com/convex"' "$work/checkout/deploy/runtime/config.json" &&
  grep -q '^docker build' "$log" && [ "$(value PROXY_URL)" = https://moved.example.com ] &&
  [ "$(value INSTALL_EDGE_NETWORK)" = apps-chat ] && [ "$(value INSTALL_PROXY_ADDRESS)" = 192.168.0.10 ] &&
  [ "$(value CADDY_TRUSTED_PROXIES)" = '172.30.0.0/16 fd00:1::/64 192.168.0.10/32' ] &&
  check ok "the run that starts it, from the prepared settings alone, writes deploy/runtime and builds (--no-runtime isn't kept)" ||
  check fail "the run that starts it, from the prepared settings alone, writes deploy/runtime and builds ($(tail -1 "$work/out"))"
# With no install yet, it makes no deploy/runtime at all (the fixture's queue included).
checkout
# shellcheck disable=SC2086
STUB_FAIL=1 install --prepare-only --no-runtime $edge_options --networks whatsapp,fixture && [ ! -s "$log" ] && [ -n "$(value BRIDGE_PRIVATE_KEY)" ] &&
  [ "$(value INSTALL_NETWORKS)" = whatsapp,fixture ] && [ ! -e "$work/checkout/deploy/runtime" ] &&
  check ok "with no install yet, --prepare-only --no-runtime writes deploy/.env and no deploy/runtime, the fixture's queue included" ||
  check fail "with no install yet, --prepare-only --no-runtime writes deploy/.env and no deploy/runtime ($(tail -1 "$work/out"); $(value INSTALL_NETWORKS))"
checkout
if install --no-runtime --host 127.0.0.1 --no-updater; then status=0; else status=$?; fi
[ "$status" != 0 ] && grep -q -- "--no-runtime goes with --prepare-only" "$work/out" && [ ! -e "$work/checkout/deploy/.env" ] && [ ! -s "$log" ] &&
  check ok "--no-runtime without --prepare-only is refused, nothing saved" || check fail "--no-runtime without --prepare-only is refused ($(tail -1 "$work/out"))"
# Back to the edge checkout the next checks use.
checkout
# shellcheck disable=SC2086
TRIODITIS_PROJECT=edge-test STUB_FAIL=1 install --prepare-only $edge_options --frame-ancestors https://home.example.com,https://x.example.com:8443 >/dev/null

# The run that starts it: the edge network's subnets, read then.
# shellcheck disable=SC2086
STUB_EDGE=apps-chat install $edge_options || true
[ "$(value CADDY_TRUSTED_PROXIES)" = '172.30.0.0/16 fd00:1::/64 192.168.0.10/32' ] &&
  check ok "starting, it trusts the edge network's subnets and the proxy" || check fail "starting, it trusts the edge network's subnets ($(value CADDY_TRUSTED_PROXIES); $(tail -3 "$work/out"))"
grep -q '^docker info' "$log" && grep -q '^docker build' "$log" && ! grep -q '^docker run' "$log" &&
  check ok "and checks Docker, builds, and makes no key in a container" || check fail "and checks Docker, builds ($(cat "$log" | tr '\n' ';'))"
# shellcheck disable=SC2086
if STUB_EDGE=other install $edge_options; then status=0; else status=$?; fi
[ "$status" != 0 ] && grep -q "edge network apps-chat doesn't exist" "$work/out" && ! grep -q '^docker build' "$log" &&
  check ok "with no edge network, it stops before building" || check fail "with no edge network, it stops before building ($(tail -2 "$work/out"))"

# Refusals, before anything is saved.
refused() {
  checkout
  if install "$@"; then status=0; else status=$?; fi
  [ "$status" != 0 ] && [ ! -e "$work/checkout/deploy/.env" ]
}
refused --prepare-only --edge-network apps-chat --trusted-proxies 1.2.3.4/32 --host 127.0.0.1 &&
  check ok "--edge-network without --public-url is refused" || check fail "--edge-network without --public-url is refused"
refused --prepare-only --public-url https://chat.example.com --edge-network apps-chat &&
  check ok "--edge-network without --trusted-proxies is refused" || check fail "--edge-network without --trusted-proxies is refused"
refused --prepare-only --public-url https://chat.example.com --proxy-address 999.1.1.1 &&
  check ok "--proxy-address that isn't an IPv4 address is refused" || check fail "a bad --proxy-address is refused"
refused --prepare-only --domain chat.example.com --proxy-address 1.2.3.4 &&
  check ok "--proxy-address in domain mode is refused" || check fail "--proxy-address in domain mode is refused"
refused --prepare-only --edge-network 'a b' --public-url https://chat.example.com --trusted-proxies 1.2.3.4/32 &&
  check ok "an --edge-network that isn't a network name is refused" || check fail "a bad --edge-network is refused"
for origin in https://home.example.com/path "javascript:alert(1)" http://home.example.com "https://a.example.com 'unsafe-inline'" '*'; do
  refused --prepare-only --host 127.0.0.1 --frame-ancestors "$origin" &&
    check ok "--frame-ancestors '$origin' is refused" || check fail "--frame-ancestors '$origin' is refused"
done
checkout
install --prepare-only --host 127.0.0.1 --frame-ancestors http://127.0.0.1:18000 --no-updater &&
  [ "$(value INSTALL_FRAME_ANCESTORS)" = http://127.0.0.1:18000 ] && check ok "a loopback http:// origin is taken, for tests" ||
  check fail "a loopback http:// origin is taken"

# An update under way.
checkout
install --prepare-only --host 127.0.0.1 --no-updater
printf 'from=%s\nto=%s\nheld-before=no\nphase=installing\nbackup=%s\n' "$(printf 'a%.0s' $(seq 40))" "$(printf 'b%.0s' $(seq 40))" "$work" \
  >"$work/checkout/deploy/.update"
if install --host 127.0.0.1 --no-updater; then status=0; else status=$?; fi
[ "$status" != 0 ] && grep -q 'An update is under way' "$work/out" && ! grep -q '^docker build' "$log" &&
  check ok "deploy/.update stops a plain run before anything is built" || check fail "deploy/.update stops a plain run ($(tail -1 "$work/out"))"
mkdir -p "$work/backup"
printf 'version=%s\n' "$(printf 'a%.0s' $(seq 40))" >"$work/backup/backup.info"
sed -i "s|^backup=.*|backup=$work/backup|" "$work/checkout/deploy/.update"
printf 'version=%s\ncreated=1\npath=%s\n' "$(printf 'a%.0s' $(seq 40))" "$work/backup" >"$work/checkout/deploy/.last-backup"
install --host 127.0.0.1 --no-updater --update-backup "$work/backup" || true
grep -q '^docker build' "$log" && check ok "the update's own run (--update-backup, every record agreeing) goes on" ||
  check fail "the update's own run goes on ($(tail -1 "$work/out"))"
printf 'version=%s\ncreated=1\npath=%s\n' "$(printf 'c%.0s' $(seq 40))" "$work/backup" >"$work/checkout/deploy/.last-backup"
if install --host 127.0.0.1 --no-updater --update-backup "$work/backup"; then status=0; else status=$?; fi
[ "$status" != 0 ] && grep -q 'deploy/.last-backup' "$work/out" && ! grep -q '^docker build' "$log" &&
  check ok "and deploy/.last-backup at another version stops it" || check fail "and deploy/.last-backup at another version stops it"
printf 'state=ready\nbackup_at=1\nrestore_id=1-0123456789abcdef\nbackup_id=x\nfresh=0\n' >"$work/checkout/deploy/.restore-settle"
install --host 127.0.0.1 --no-updater || true
grep -q '^docker build' "$log" && check ok "a restore's run gets past it (the restore is how an update is undone)" ||
  check fail "a restore's run gets past it ($(tail -1 "$work/out"))"
rm -f "$work/checkout/deploy/.update" "$work/checkout/deploy/.restore-settle"

# --images-from.
id() { printf 'sha256:%064d' "$1"; }
printf 'install-test/node:x1=%s\ninstall-test/bridge-host:x1=%s\ninstall-test/login-browser:x1=%s\ninstall-test/web:x1=%s\n' \
  "$(id 1)" "$(id 2)" "$(id 3)" "$(id 4)" >"$work/images"
printf 'node=%s\nbridge-host=%s\nlogin-browser=%s\nweb=%s\n' "$(id 1)" "$(id 2)" "$(id 3)" "$(id 9)" >"$work/ids"
checkout
TRIODITIS_PROJECT=install-test install --prepare-only --host 127.0.0.1 --no-updater
if install --host 127.0.0.1 --no-updater --images-from x1 --image-ids "$work/ids"; then status=0; else status=$?; fi
[ "$status" != 0 ] && grep -q "isn't the image" "$work/out" && ! grep -q '^docker tag' "$log" && ! grep -q '^docker build' "$log" &&
  check ok "--images-from: an image that isn't the recorded one refuses, nothing tagged or built" || check fail "--images-from refuses a different image ($(tail -1 "$work/out"))"
sed -i "s|^web=.*|web=$(id 4)|" "$work/ids"
install --host 127.0.0.1 --no-updater --images-from x1 --image-ids "$work/ids" || true
[ "$(grep -c '^docker tag install-test/[a-z-]*:x1 install-test/[a-z-]*:local$' "$log")" = 4 ] && ! grep -q '^docker build' "$log" &&
  [ "$(sed -n 's|^install-test/web:local=||p' "$work/images" | tail -1)" = "$(id 4)" ] &&
  check ok "--images-from: the recorded images are tagged :local, and nothing is built" || check fail "--images-from tags the images ($(grep '^docker \(tag\|build\)' "$log" | tr '\n' ';'))"
sed -i '/^install-test\/login-browser:x1=/d' "$work/images"
if install --host 127.0.0.1 --no-updater --images-from x1; then status=0; else status=$?; fi
[ "$status" != 0 ] && grep -q "There's no image install-test/login-browser:x1" "$work/out" && ! grep -q '^docker tag' "$log" &&
  check ok "--images-from: a missing image refuses, nothing tagged" || check fail "--images-from: a missing image refuses"

# A standalone install, as the installer before these options made it.
base=518aa588
if git -C "$repo" cat-file -e "$base:deploy/install/install.sh" 2>/dev/null; then
  mkdir -p "$work/base/scripts"
  git -C "$repo" show "$base:deploy/install/install.sh" >"$work/base/install.sh"
  git -C "$repo" show "$base:deploy/install/env-names" >"$work/base/env-names"
  for file in $(git -C "$repo" ls-tree --name-only "$base" deploy/scripts/); do
    git -C "$repo" show "$base:$file" >"$work/base/scripts/$(basename "$file")"
  done
  for options in "--host 127.0.0.1 --bind 127.0.0.1 --port 18999" "--public-url https://proxy.invalid:8443" \
    "--host 192.168.7.7 --networks whatsapp,signal --no-updater"; do
    for side in base new; do
      if [ "$side" = base ]; then checkout "$work/base/install.sh" "$work/base/scripts" "$work/base/env-names"; else checkout; fi
      # shellcheck disable=SC2086
      TRIODITIS_PROJECT=same-test install $options || true
      grep -v '^docker run' "$log" >"$work/calls.$side"
      sed 's/=.*//' "$work/checkout/deploy/.env" | sort >"$work/names.$side"
      grep -vE '^(POSTGRES_PASSWORD|CONVEX_INSTANCE_SECRET|BETTER_AUTH_SECRET|GATEWAY_SECRET|TRIODITIS_INTERNAL_TOKEN|LOGIN_BROWSER_TOKEN|TRIODITIS_SETUP_TOKEN|UPDATER_SECRET|BACKUP_KEY|(BRIDGE|AGENT_ACCESS|BRIDGE_SIGNING)_(PUBLIC|PRIVATE)_KEY|INSTALL_(EDGE_NETWORK|PROXY_ADDRESS|FRAME_ANCESTORS)|TRIODITIS_VERSION)=' \
        "$work/checkout/deploy/.env" | sort >"$work/settings.$side"
      cp "$work/checkout/deploy/runtime/config.json" "$work/config.$side" 2>/dev/null || echo none >"$work/config.$side"
    done
    cmp -s "$work/settings.base" "$work/settings.new" && cmp -s "$work/config.base" "$work/config.new" &&
      check ok "standalone ($options): the same settings and runtime config as before" ||
      check fail "standalone ($options): the same settings as before ($(diff "$work/settings.base" "$work/settings.new" | tr '\n' ';'))"
    # The three edge settings, and BSK's pair (ADR 0016 of the v2 repository, phase 3 slice 3a:
    # made beside BK on every install that has none).
    [ "$(comm -13 "$work/names.base" "$work/names.new" | tr '\n' ' ')" = 'BRIDGE_SIGNING_PRIVATE_KEY BRIDGE_SIGNING_PUBLIC_KEY INSTALL_EDGE_NETWORK INSTALL_FRAME_ANCESTORS INSTALL_PROXY_ADDRESS ' ] &&
      [ -z "$(comm -23 "$work/names.base" "$work/names.new")" ] &&
      check ok "standalone ($options): only the three new settings are added, each empty, and BSK's pair" ||
      check fail "standalone ($options): only the three new settings ($(comm -3 "$work/names.base" "$work/names.new" | tr '\n' ' '))"
    cmp -s "$work/calls.base" "$work/calls.new" && check ok "standalone ($options): the same Docker calls, but for the key pairs' container" ||
      check fail "standalone ($options): the same Docker calls ($(diff "$work/calls.base" "$work/calls.new" | tr '\n' ';'))"
  done
else
  echo "  skipped: the installer before these options ($base) isn't in this clone's history"
fi

if [ "$failures" = 0 ]; then echo "PASS: $test_name"; else echo "FAIL: $test_name ($failures failed)" >&2; exit 1; fi
