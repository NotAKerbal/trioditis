#!/bin/sh
# What the bundle's Caddyfile passes to Convex's port 3210, and the framing policy it sends. It
# runs in front of a stand-in backend (a Caddy that answers with the path it was asked for), so
# nothing is built:
# - under /convex, exactly the client API: query, query_ts, query_at_ts, mutation, action,
#   function, debug_event and <version>/sync reach the backend, without the prefix;
# - everything else under /convex is a 404 from Caddy and never reaches the backend: the bare
#   prefix, /convex/, the HTTP actions under /convex/http, the admin and deploy API
#   (check_admin_key, deploy2, push_config), a path that only starts like an allowed one, and
#   an encoded slash, a doubled slash or a dot segment that would lead to one;
# - /api/auth/*, /mcp and OAuth discovery still reach the HTTP actions (3211);
# - every answer, proxied, static, or a 404, carries Content-Security-Policy frame-ancestors
#   'self', plus the origins TRIODITIS_FRAME_ANCESTORS gives;
# - a policy the backend sends itself is kept beside it.
# TRIODITIS_CADDYFILE=<path> tests another Caddyfile.
# shellcheck disable=SC2015 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "Caddy passes only Convex's client API, and says who may frame the app"
caddyfile=${TRIODITIS_CADDYFILE:-$repo/deploy/compose/Caddyfile}
caddy=caddy:2.10-alpine@sha256:4c6e91c6ed0e2fa03efd5b44747b625fec79bc9cd06ac5235a779726618e530d
network="$project-net"
docker network create "$network" >/dev/null

cat >"$root/backend.caddy" <<'CADDY'
{
	admin off
	auto_https off
}
:3210 {
	header /api/query Content-Security-Policy "frame-ancestors 'none'"
	respond "3210:{http.request.uri}"
}
:3211 {
	respond "3211:{http.request.uri}"
}
CADDY
cp "$caddyfile" "$root/Caddyfile"
docker run -d --name "$project-backend" --network "$network" --network-alias backend --log-driver none \
  -v "$root/backend.caddy:/etc/caddy/Caddyfile:ro" "$caddy" >/dev/null
docker run -d --name "$project-client" --network "$network" --log-driver none --entrypoint sleep "$tool" 3600 >/dev/null
# front <frame ancestors>: (re)starts the bundle's Caddy with those.
front() {
  docker rm -f "$project-front" >/dev/null 2>&1 || true
  docker run -d --name "$project-front" --network "$network" --log-driver none \
    -e TRIODITIS_SITE_ADDRESS=:80 -e CADDY_GLOBAL_OPTIONS='auto_https off' -e CADDY_TRUSTED_PROXIES='' \
    -e TRIODITIS_FRAME_ANCESTORS="$1" -v "$root/Caddyfile:/etc/caddy/Caddyfile:ro" "$caddy" >/dev/null
  for _ in $(seq 50); do
    docker exec "$project-client" wget -qO- "http://$project-front/api/auth/ok" >/dev/null 2>&1 && return
    sleep 0.2
  done
}
# raw <path>: the whole answer to a GET from the client. socat sends the path exactly as given,
# so an encoded slash or a dot segment reaches Caddy as written; the request side stays open a
# moment, since a client that half-closes its connection makes Caddy give up on a proxied
# answer.
raw() {
  docker exec "$project-client" sh -c "{ printf 'GET %s HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n' '$1'; sleep 1; } |
    socat -t 5 - TCP:$project-front:80" 2>/dev/null | tr -d '\r'
}
# ask <path>: "<status> <body>".
ask() {
  raw "$1" |
    awk 'NR == 1 { status = $2 } body { text = text $0 } /^$/ { body = 1 } END { print status " " text }'
}
# headers <path>: the answer's headers.
headers() { raw "$1" | sed '/^$/q'; }

front ''
for path in /convex/api/query /convex/api/query_ts /convex/api/query_at_ts /convex/api/mutation /convex/api/action \
  /convex/api/function /convex/api/debug_event /convex/api/1.50.0/sync /convex/api/0.1+x/sync; do
  [ "$(ask "$path")" = "200 3210:${path#/convex}" ] && check ok "$path reaches Convex as ${path#/convex}" ||
    check fail "$path reaches Convex as ${path#/convex} ($(ask "$path"))"
done
[ "$(ask '/convex/api/query?x=1')" = "200 3210:/api/query?x=1" ] && check ok "with its query string" ||
  check fail "with its query string ($(ask '/convex/api/query?x=1'))"
for path in /convex /convex/ /convex/http/api/auth/get-session /convex/api/check_admin_key /convex/api/deploy2/start_push \
  /convex/api/push_config /convex/api/query/x /convex/api/queryx /convex/api/sync /convex/api/x/sync /convex/api/1.0/sync/x \
  /convex/version /convex/api/1.0/../check_admin_key /convex/api/%2e%2e/check_admin_key /convex/api/query%2f..%2fcheck_admin_key \
  /convex//api/check_admin_key /convex/./api/push_config /convex/api//check_admin_key; do
  answer=$(ask "$path")
  case "$answer" in
    *3210:* | *3211:*) check fail "$path is refused, never proxied ($answer)" ;;
    '404 '*) check ok "$path answers 404" ;;
    '400 '*) check ok "$path is refused as malformed ($answer)" ;;
    *) check fail "$path answers 404 ($answer)" ;;
  esac
done
for path in /api/auth/get-session /mcp /.well-known/oauth-authorization-server; do
  [ "$(ask "$path")" = "200 3211:$path" ] && check ok "$path still reaches the HTTP actions" ||
    check fail "$path still reaches the HTTP actions ($(ask "$path"))"
done

# The framing policy, on a proxied answer, a static one and a 404.
policy() { headers "$1" | sed -n 's/^[Cc]ontent-[Ss]ecurity-[Pp]olicy: //p'; }
for path in /api/auth/get-session /convex/api/mutation /config.json /convex/api/check_admin_key /; do
  [ "$(policy "$path")" = "frame-ancestors 'self' " ] || [ "$(policy "$path")" = "frame-ancestors 'self'" ] &&
    check ok "$path: frame-ancestors 'self' by default" || check fail "$path: frame-ancestors 'self' by default ($(policy "$path"))"
done
[ "$(headers / | grep -ci '^x-frame-options')" = 0 ] && check ok "and no X-Frame-Options beside it" ||
  check fail "and no X-Frame-Options beside it"
front 'https://home.example.com https://other.example.com:8443'
[ "$(policy /api/auth/get-session)" = "frame-ancestors 'self' https://home.example.com https://other.example.com:8443" ] &&
  check ok "--frame-ancestors' origins are added after 'self'" || check fail "--frame-ancestors' origins are added after 'self' ($(policy /api/auth/get-session))"
[ "$(policy /convex/api/query | sort | tr '\n' '|')" = "frame-ancestors 'none'|frame-ancestors 'self' https://home.example.com https://other.example.com:8443|" ] &&
  check ok "a policy the backend sends is kept beside it" || check fail "a policy the backend sends is kept beside it ($(policy /convex/api/query | tr '\n' '|'))"

finish
