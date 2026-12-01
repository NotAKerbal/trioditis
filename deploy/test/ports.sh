#!/bin/sh
# Only Caddy is published, in every mode and combination of compose files (and every
# profile): deploy/scripts/check-ports.sh, which the installer runs, passes for each. It
# catches a backend or other service published by mistake. And no sidecar (hairpin,
# loopback) forwards to the Convex backend's ports.
# shellcheck disable=SC2015,SC2143 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "only Caddy is published"
cat >>"$root/deploy/.env" <<'EOF'
HTTP_PORT=18080
HTTP_BIND=127.0.0.1
LOOPBACK_PORT=18080
HAIRPIN_BIND=172.17.0.1
HAIRPIN_PORT=8443
HAIRPIN_TARGET=100.64.0.5
CADDY_SITE_ADDRESS=:80
INSTALL_EDGE_NETWORK=apps-messages
INSTALL_PROXY_ADDRESS=192.168.0.10
EOF
check_ports="$repo/deploy/scripts/check-ports.sh"
# Every profile's services, as the installer checks them (deploy/trioditis passes on no
# global options, so this calls Compose as the installer does).
all_profiles_config() {
  (cd "$root/deploy/compose" && docker compose --env-file "$root/deploy/.env" -p "$project" --profile '*' config "$@")
}

# The files install.sh can choose.
for files in compose.yml compose.yml:compose.loopback.yml compose.yml:compose.hostmap.yml \
  compose.yml:compose.hostmap.yml:compose.hairpin.yml compose.yml:compose.domain.yml:compose.hostmap.yml \
  compose.yml:compose.domain.yml:compose.hostmap.yml:compose.ipv6.yml compose.yml:compose.proxyaddr.yml \
  compose.yml:compose.edge.yml compose.yml:compose.edge.yml:compose.proxyaddr.yml; do
  sed -i "s/^COMPOSE_FILE=.*/COMPOSE_FILE=$files/" "$root/deploy/.env"
  config=$(all_profiles_config 2>&1) || { check fail "$files: compose config"; echo "$config" >&2; continue; }
  out=$(echo "$config" | sh "$check_ports") && check ok "$files publishes only Caddy" ||
    check fail "$files publishes only Caddy ($out)"
  # The sidecars' commands, and what they forward to.
  sidecars=$(echo "$config" | awk '/^  [^ ]/ { s = $1 } s ~ /^(hairpin|loopback):$/' )
  echo "$sidecars" | grep -qE 'backend:321[01]|:321[01]\b' &&
    check fail "$files: a sidecar forwards to the backend's ports" ||
    check ok "$files: no sidecar forwards to the backend's ports"
done

# Behind another server's edge: nothing at all is published, Caddy joins the edge's network as
# messages-web, and only the backend gets the proxy's address for the public name.
sed -i "s/^COMPOSE_FILE=.*/COMPOSE_FILE=compose.yml:compose.edge.yml:compose.proxyaddr.yml/" "$root/deploy/.env"
config=$(all_profiles_config --format json)
echo "$config" | node -e '
  let text = ""
  process.stdin.on("data", (d) => (text += d)).on("end", () => {
    const c = JSON.parse(text)
    const published = Object.entries(c.services).filter(([, s]) => (s.ports ?? []).length > 0).map(([n]) => n)
    const edge = c.services.caddy.networks?.edge
    const hosts = Object.entries(c.services).filter(([, s]) => s.extra_hosts).map(([n, s]) => n + ":" + JSON.stringify(s.extra_hosts))
    const ok = published.length === 0 && edge?.aliases?.includes("messages-web") && c.networks.edge.external === true &&
      c.networks.edge.name === "apps-messages" && hosts.length === 1 && hosts[0].startsWith("backend:") && hosts[0].includes("192.168.0.10")
    console.log(ok ? "ok" : "published=" + published + " edge=" + JSON.stringify(edge) + " hosts=" + hosts)
  })' >"$root/edge.out" 2>&1 || true
[ "$(cat "$root/edge.out")" = ok ] && check ok "edge mode publishes nothing, joins the edge network as messages-web, and maps the public name to the proxy for the backend only" ||
  check fail "edge mode: $(cat "$root/edge.out")"

# The check itself catches a mistake: the backend, or another service, published.
sed -i "s/^COMPOSE_FILE=.*/COMPOSE_FILE=compose.yml:mistake.yml/" "$root/deploy/.env"
printf 'services:\n  backend:\n    ports:\n      - 127.0.0.1:13210:3210\n' >"$root/deploy/compose/mistake.yml"
out=$(all_profiles_config | sh "$check_ports") && check fail "a published backend is caught" ||
  { echo "$out" | grep -q "backend publishes the Convex port 3210" && check ok "a published backend is caught" || check fail "a published backend is caught ($out)"; }
printf 'services:\n  gateway:\n    ports:\n      - 8601:8601\n' >"$root/deploy/compose/mistake.yml"
out=$(all_profiles_config | sh "$check_ports") && check fail "another published service is caught" ||
  { echo "$out" | grep -q "gateway publishes port 8601" && check ok "another published service is caught" || check fail "another published service is caught ($out)"; }

finish
