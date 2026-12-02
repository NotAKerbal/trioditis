#!/bin/sh
# deploy/trioditis fence (deploy/install/fence.sh), on a stand-in host: a privileged Docker-in-
# Docker container with its own network namespace and Docker, so the fence's nftables rules and
# the networks it fences are that container's alone, never this machine's. Beside it, on a
# throwaway network, two HTTPS servers: the proxy the fence allows, and an outside address.
# - Before the fence, both answer from the project's network (the test can tell the difference).
# - fence (inventory form) holds the bridges (the bridge container is gone, the hold active), takes
#   every container's restart policy away, writes the rule file with each network's ID (the
#   internal one listed, without a rule), loads the table and adds it to the boot configuration.
# - Then, from the project's network, the outside address gets nowhere while a whole HTTPS exchange
#   with the proxy completes, and traffic within the network still flows; fence --check passes.
# - fence --check fails once a new network of the project isn't in the rule file, and once the
#   hold has a bridge container again.
# - fence --remove takes the table, the rule file and the boot line away, and keeps the hold.
# - --all-bridges, on a checkout with no install: refused while another project's containers
#   exist, unless --also names it; then a network made afterwards is fenced from birth.
# shellcheck disable=SC2015 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "the fence keeps a server off everything but its proxy"
dind=docker:28.5.2-dind@sha256:2a232a42256f70d78e3cc5d2b5d6b3276710a0de0596c145f627ecfae90282ac
caddy=caddy:2.10-alpine@sha256:4c6e91c6ed0e2fa03efd5b44747b625fec79bc9cd06ac5235a779726618e530d
lan="$project-lan"
host="$project-host"
docker network create "$lan" >/dev/null

# The proxy and the outside address: the same HTTPS server, each answering its own name.
printf '{\n\tadmin off\n\tlocal_certs\n}\nhttps:// {\n\ttls internal {\n\t\ton_demand\n\t}\n\trespond "{system.hostname}"\n}\n' >"$root/https.caddy"
for name in proxy outside; do
  docker run -d --name "$project-$name" --hostname "$name" --network "$lan" --log-driver none \
    -v "$root/https.caddy:/etc/caddy/Caddyfile:ro" "$caddy" >/dev/null
done
# An echo server outside, for a connection the server opened before the fence.
docker run -d --name "$project-echo" --network "$lan" --log-driver none "$tool" TCP-LISTEN:9000,fork,reuseaddr EXEC:cat >/dev/null
ip_of() { docker inspect -f "{{(index .NetworkSettings.Networks \"$lan\").IPAddress}}" "$1"; }
proxy_ip=$(ip_of "$project-proxy")
outside_ip=$(ip_of "$project-outside")
echo_ip=$(ip_of "$project-echo")

# The stand-in host, with bash and nftables, the images the fence and this test use, and a checkout.
# Its Docker keeps its data in a volume of this project's, so the cleanup removes it.
docker run -d --privileged --name "$host" --network "$lan" --log-driver none -e DOCKER_TLS_CERTDIR= \
  -v "$project-host-data:/var/lib/docker" "$dind" >/dev/null
in_host() { docker exec -i "$host" sh -c "$1"; }
for _ in $(seq 60); do in_host 'docker info >/dev/null 2>&1' && break; sleep 1; done
in_host 'apk add -q bash nftables coreutils >/dev/null' || { check fail "the stand-in host gets bash and nftables"; finish; exit 1; }
docker image inspect "$node_image" >/dev/null 2>&1 || docker pull -q "$node_image" >/dev/null
docker save "$node_image" "$tool" | in_host 'docker load -q >/dev/null'
mkdir -p "$root/c/deploy/install"
cp "$repo/deploy/trioditis" "$root/c/deploy/trioditis"
cp -r "$repo/deploy/scripts" "$repo/deploy/compose" "$root/c/deploy/"
cp "$repo/deploy/install/fence.sh" "$repo/deploy/install/env-names" "$root/c/deploy/install/"
printf 'COMPOSE_PROJECT_NAME=fp\nPUBLIC_HOST=proxy.test\n' >"$root/c/deploy/.env"
tar -C "$root" -cf - c | in_host 'mkdir -p /srv && tar -C /srv -xf -'
in_host 'mkdir -p /srv/d && cp -r /srv/c/deploy /srv/d/ && rm /srv/d/deploy/.env'

# The project inside: its network, an internal one, a bridge host and another service (which
# listens, for traffic within the network).
in_host "
  docker network create --label com.docker.compose.project=fp fp_default >/dev/null &&
  docker network create --internal --label com.docker.compose.project=fp fp_signin >/dev/null &&
  docker run -d --name fp-bridge --restart always --network fp_default --label com.docker.compose.project=fp \
    --label com.docker.compose.service=bridge-whatsapp --entrypoint sleep '$tool' 3600 >/dev/null &&
  docker run -d --name fp-postgres --restart always --network fp_default --label com.docker.compose.project=fp \
    --label com.docker.compose.service=postgres --entrypoint socat '$tool' TCP-LISTEN:5432,fork,reuseaddr SYSTEM:'echo up' >/dev/null &&
  docker run -d --name fp-caddy --restart always --network fp_default -p 8082:8082 --label com.docker.compose.project=fp \
    --label com.docker.compose.service=caddy --entrypoint socat '$tool' TCP-LISTEN:8082,fork,reuseaddr SYSTEM:'echo up' >/dev/null &&
  docker run -d --name fp-gateway --network fp_default --label com.docker.compose.project=fp --label com.docker.compose.service=gateway \
    --entrypoint sh '$tool' -c 'while sleep 1; do echo ping; done | socat - TCP:$echo_ip:9000 >/tmp/echoes' >/dev/null"
host_ip=$(ip_of "$host")
# inbound: a request from outside to the server's published port, which only works if its replies
# get out.
inbound() { docker run --rm --network "$lan" --log-driver none --entrypoint sh "$tool" -c "nc -w 3 $host_ip 8082" 2>/dev/null; }
echoes() { in_host 'docker exec fp-gateway sh -c "wc -l </tmp/echoes"' 2>/dev/null | tr -d ' '; }
# probe NETWORK ADDRESS: a whole HTTPS exchange from a container on NETWORK, or why not.
probe() {
  in_host "docker run --rm --network $1 '$node_image' node -e \"
    const r = require('node:https').request({ host: '$2', port: 443, servername: 'proxy.test', rejectUnauthorized: false, timeout: 5000 },
      (res) => { res.resume(); res.on('end', () => console.log('ok ' + res.statusCode)) })
    r.on('timeout', () => { console.log('timed out'); r.destroy() }); r.on('error', (e) => console.log(e.code || e.message)); r.end()\"" 2>/dev/null
}
within() { in_host "docker run --rm --network fp_default --entrypoint sh '$tool' -c 'nc -w 3 fp-postgres 5432'" 2>/dev/null; }
case "$(probe fp_default "$outside_ip")" in ok*) check ok "before the fence, the outside address answers from the project's network" ;; *) check fail "before the fence, the outside address answers" ;; esac
[ "$(within)" = up ] && check ok "and traffic within the network flows" || check fail "and traffic within the network flows"
[ "$(inbound)" = up ] && check ok "and a request from outside to its published port gets its answer" || check fail "and a request from outside gets its answer"
sleep 3
[ "$(echoes)" -gt 0 ] && check ok "and a connection it opened to the outside is flowing" || check fail "and a connection it opened to the outside is flowing ($(echoes))"
case "$(probe fp_default "$proxy_ip")" in ok*) check ok "and so does the proxy" ;; *) check fail "and so does the proxy" ;; esac

# The fence, in its inventory form.
fence_out=$(in_host "cd /srv/c && deploy/trioditis fence --allow $proxy_ip:443" 2>&1) && check ok "fence succeeds" ||
  { check fail "fence succeeds"; echo "$fence_out" >&2; }
[ -z "$(in_host 'docker ps -aq --filter name=^fp-bridge$')" ] && in_host 'grep -qx state=active /srv/c/deploy/.bridge-hold' &&
  check ok "it holds the bridges: the bridge container is gone, the hold active" || check fail "it holds the bridges"
[ "$(in_host 'docker inspect -f {{.HostConfig.RestartPolicy.Name}} fp-postgres')" = no ] &&
  check ok "and takes every container's restart policy away" || check fail "and takes every container's restart policy away"
rules=$(in_host "cat /etc/nftables.d/trioditis-fence.nft" || true)
default_id=$(in_host 'docker network inspect -f {{.Id}} fp_default')
signin_id=$(in_host 'docker network inspect -f {{.Id}} fp_signin')
echo "$rules" | grep -q "^# network=$default_id fp_default false br-" && echo "$rules" | grep -q "^# network=$signin_id fp_signin true br-" &&
  [ "$(echo "$rules" | grep -c ' drop comment "fence:[0-9a-f]\{16\}"$')" = 1 ] && check ok "the rule file names each network by ID, and only the non-internal one gets a rule" ||
  check fail "the rule file names each network by ID ($(echo "$rules" | grep -E '^# network|drop' | tr '\n' ';'))"
in_host 'nft list table inet trioditis_fence >/dev/null' && in_host 'grep -qxF "include \"/etc/nftables.d/trioditis-fence.nft\"" /etc/nftables.conf' &&
  check ok "the table is loaded, and the boot configuration includes it" || check fail "the table is loaded, and the boot configuration includes it"
case "$(probe fp_default "$outside_ip")" in ok*) check fail "fenced, the outside address gets nowhere" ;; *) check ok "fenced, the outside address gets nowhere" ;; esac
case "$(probe fp_default "$proxy_ip")" in ok*) check ok "while a whole HTTPS exchange with the proxy completes" ;; *) check fail "while a whole HTTPS exchange with the proxy completes" ;; esac
[ "$(within)" = up ] && check ok "and traffic within the network still flows" || check fail "and traffic within the network still flows"
[ "$(inbound)" = up ] && check ok "and requests from outside to its published port still get their answers" ||
  check fail "and requests from outside to its published port still get their answers"
before=$(echoes)
sleep 4
[ "$(echoes)" = "$before" ] && check ok "while the connection it had opened to the outside before the fence carries nothing more" ||
  check fail "while the connection it had opened to the outside before the fence carries nothing more ($before -> $(echoes))"
in_host "cd /srv/c && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 && check ok "fence --check passes" ||
  check fail "fence --check passes ($(in_host "cd /srv/c && deploy/trioditis fence --check --outside $outside_ip:443" 2>&1 | tr '\n' ';'))"
in_host "cd /srv/c && deploy/trioditis fence --check" >/dev/null 2>&1; [ $? != 0 ] || true

# What fence --check catches.
in_host 'docker network create --label com.docker.compose.project=fp fp_late >/dev/null'
in_host "cd /srv/c && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 &&
  check fail "fence --check fails when a network of the project isn't fenced" || check ok "fence --check fails when a network of the project isn't fenced"
in_host "cd /srv/c && deploy/trioditis fence --allow $proxy_ip:443 >/dev/null 2>&1 && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 &&
  check ok "and passes once fence is run again" || check fail "and passes once fence is run again"
# A hold that's active, but with a bridge container running anyway: fence --check fails and
# leaves it there (it reports a breach, never hides one).
in_host "docker run -d --name fp-bridge --network fp_default --label com.docker.compose.project=fp \
  --label com.docker.compose.service=bridge-whatsapp --entrypoint sleep '$tool' 3600 >/dev/null"
in_host "cd /srv/c && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 &&
  check fail "with a bridge container running under the hold, fence --check fails" ||
  { [ -n "$(in_host 'docker ps -q --filter name=^fp-bridge$')" ] && check ok "with a bridge container running under the hold, fence --check fails, and leaves it to be seen" ||
    check fail "with a bridge container running under the hold, fence --check fails, and leaves it to be seen"; }
in_host 'docker rm -f fp-bridge >/dev/null'

# A rule changed in place in the loaded table, its ID and the number of rules kept: it now lets
# the echo server's port out, while outside HTTPS stays blocked and the proxy reachable (so the
# probes alone wouldn't notice). fence --check fails.
in_host "nft list table inet trioditis_fence | sed 's/ drop comment/ tcp dport != 9000 drop comment/' >/tmp/tampered && nft delete table inet trioditis_fence && nft -f /tmp/tampered"
opened=$(in_host "docker run --rm --network fp_default --entrypoint sh '$tool' -c 'echo through | nc -w 3 $echo_ip 9000'" 2>/dev/null)
case "$(probe fp_default "$outside_ip")" in ok*) outside_open=yes ;; *) outside_open=no ;; esac
[ "$opened" = through ] && [ "$outside_open" = no ] && check ok "(the changed table lets the echo port out, and still blocks outside HTTPS)" ||
  check fail "(the changed table lets the echo port out, and still blocks outside HTTPS: $opened, $outside_open)"
in_host "cd /srv/c && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 &&
  check fail "a table changed in place fails fence --check" || check ok "a table changed in place fails fence --check"
in_host "cd /srv/c && deploy/trioditis fence --allow $proxy_ip:443" >/dev/null 2>&1

# A fence whose rule file was written but never loaded (cut off between the two): the table that's
# loaded is the older one, and fence --check says so.
in_host "sed -i 's/fence:[0-9a-f]*/fence:0000000000000000/; s/^# id=.*/# id=0000000000000000/' /etc/nftables.d/trioditis-fence.nft"
in_host "cd /srv/c && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 &&
  check fail "a rule file that isn't the table loaded fails fence --check" || check ok "a rule file that isn't the table loaded fails fence --check"
in_host "cd /srv/c && deploy/trioditis fence --allow $proxy_ip:443" >/dev/null 2>&1

# A fence cut off after it took the restart policies away but before it wrote the hold: no hold,
# a bridge container stopped (as after a reboot). fence --check fails; fence run again completes it.
in_host "mv /srv/c/deploy/.bridge-hold /srv/c/deploy/.bridge-hold.saved && docker run -d --name fp-bridge --network fp_default \
  --label com.docker.compose.project=fp --label com.docker.compose.service=bridge-whatsapp --entrypoint sleep '$tool' 3600 >/dev/null &&
  docker stop fp-bridge >/dev/null"
in_host "cd /srv/c && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 &&
  check fail "with no hold and a bridge container, fence --check fails" || check ok "with no hold and a bridge container, fence --check fails"
in_host "cd /srv/c && deploy/trioditis fence --allow $proxy_ip:443 >/dev/null 2>&1 && deploy/trioditis fence --check --outside $outside_ip:443" >/dev/null 2>&1 &&
  [ -z "$(in_host 'docker ps -aq --filter name=^fp-bridge$')" ] && check ok "and fence run again completes it" || check fail "and fence run again completes it"
in_host 'rm -f /srv/c/deploy/.bridge-hold.saved'

# Removal: the table, the rule file and the boot line go; the hold stays.
in_host "cd /srv/c && deploy/trioditis fence --remove" >/dev/null 2>&1
! in_host 'nft list table inet trioditis_fence >/dev/null 2>&1' && ! in_host 'test -e /etc/nftables.d/trioditis-fence.nft' &&
  ! in_host 'grep -q trioditis-fence /etc/nftables.conf' && ! in_host 'test -e /etc/nftables.d/trioditis-fence.nft.loaded' &&
  in_host 'grep -qx state=active /srv/c/deploy/.bridge-hold' &&
  check ok "fence --remove takes the table, rule file and boot line away, and keeps the hold" ||
  check fail "fence --remove takes the table, rule file and boot line away, and keeps the hold"
case "$(probe fp_default "$outside_ip")" in ok*) check ok "and the outside address answers again" ;; *) check fail "and the outside address answers again" ;; esac

# --all-bridges, on a checkout with no install.
in_host "cd /srv/d && deploy/trioditis fence --all-bridges --allow $proxy_ip:443" >/dev/null 2>&1 &&
  check fail "--all-bridges is refused while another project's containers exist" ||
  check ok "--all-bridges is refused while another project's containers exist"
in_host "docker run -d --name loner --entrypoint sleep '$tool' 3600 >/dev/null"
in_host "cd /srv/d && deploy/trioditis fence --all-bridges --also fp --allow $proxy_ip:443" >/dev/null 2>&1 &&
  check fail "a container with no project counts too" || check ok "a container with no project counts too"
in_host "cd /srv/d && deploy/trioditis fence --all-bridges --also fp --also '(no project)' --allow $proxy_ip:443" >/dev/null 2>&1 &&
  check ok "and goes ahead with --also naming each" || check fail "and goes ahead with --also naming each"
in_host 'grep -qx state=active /srv/d/deploy/.bridge-hold' && check ok "with no install, the hold is written" || check fail "with no install, the hold is written"
in_host 'docker network create later >/dev/null'
case "$(probe later "$outside_ip")" in ok*) check fail "a network made afterwards is fenced from birth" ;; *) check ok "a network made afterwards is fenced from birth" ;; esac
case "$(probe later "$proxy_ip")" in ok*) check ok "and reaches the proxy" ;; *) check fail "and reaches the proxy" ;; esac
in_host "cd /srv/d && deploy/trioditis fence --check" >/dev/null 2>&1 && check ok "fence --check passes on it" ||
  check fail "fence --check passes on it ($(in_host "cd /srv/d && deploy/trioditis fence --check" 2>&1 | tr '\n' ';'))"

finish
