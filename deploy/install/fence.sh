#!/usr/bin/env bash
# Fences this server off the networks it bridges, so a copy of it elsewhere can take over without
# two copies ever talking to WhatsApp, Signal and the rest at once. `deploy/trioditis fence` runs
# this, as root (sudo), holding the install's lock. See docs: Managed by another server, Fences.
#
#   deploy/trioditis fence --allow <IPv4>:<port> [--all-bridges [--also <project>]...]
#                          [--network <name>]... [--rules <file>] [--boot-conf <file>] [--no-boot]
#   deploy/trioditis fence --check [--outside <IPv4>:<port>] [--rules <file>]
#   deploy/trioditis fence --remove [--rules <file>] [--boot-conf <file>]
#
# fence: (1) holds the bridges (deploy/.bridge-hold, in its crash-safe order: lifecycle.sh),
# (2) takes every container of the project's restart policy away, and (3) writes an nftables
# table of its own, `inet trioditis_fence`, to a rule file (default
# /etc/nftables.d/trioditis-fence.nft), loads it, and has the host's nftables service load it at
# boot (an include line in /etc/nftables.conf, and the service enabled where systemd runs). Its
# forward chain drops every packet that comes in from a fenced bridge and leaves by another
# interface, except replies on connections that came in (ct direction reply: a connection the
# server opened itself, even before the fence, is cut) and every packet of a TCP connection to the
# one allowed address and port: the proxy, through which the backend
# fetches its sign-in keys. Traffic within a bridge (container to container) is untouched.
#
# Which bridges: by default, every network of the project (by its Compose label) and those
# --network names (the edge network of a server behind another's edge, which install.sh's
# --edge-network saved, is added by itself), each by its bridge's name (the network's
# com.docker.network.bridge.name, else br- and the first 12 hex digits of its ID); internal
# networks reach nothing and are listed without a rule. The rule file records each network's ID.
# With --all-bridges, every Docker bridge there is or will be (docker0 and br-*), for a host where
# nothing else needs to reach out: networks a restore makes later are fenced from birth. It refuses
# while containers of any other project exist, unless --also names each such project. It works on
# a checkout with no install yet (the hold is then only the file).
#
# fence --check fails unless: the hold is active with no bridge container; the table is loaded;
# (inventory form) every non-internal network of the project is in the rule file with the same ID;
# and from a throwaway container on each non-internal network of the project, an HTTPS request to
# an outside address (default 1.1.1.1:443) gets nowhere while a whole HTTPS exchange with the
# allowed proxy (TLS for PUBLIC_HOST, then any HTTP answer, whatever its status) succeeds.
#
# fence --remove deletes the table, the rule file and the include line. The hold stays:
# deploy/trioditis start-bridges lifts it.
#
# Everything is in functions and the last line calls main.
set -euo pipefail

here=$(cd "$(dirname "$0")/.." && pwd)
env_file="$here/.env"

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

# shellcheck source=deploy/scripts/env.sh
. "$here/scripts/env.sh"
# shellcheck source=deploy/scripts/lifecycle.sh
. "$here/scripts/lifecycle.sh"

table=trioditis_fence
# The bundle's Node image (as deploy/trioditis's), for the HTTPS probes.
node_image=node:24.21-bookworm-slim@sha256:d6aa754f16b3197301076f047b5def2f02ea1dbbc2ca920407d46d7ec7f87b20

ipv4_octet='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])'
check_endpoint() {
  local port=${2##*:}
  [[ "$2" =~ ^$ipv4_octet(\.$ipv4_octet){3}:[0-9]{1,5}$ ]] && [ "$((10#$port))" -ge 1 ] && [ "$((10#$port))" -le 65535 ] ||
    die "$1 takes <IPv4 address>:<port>, such as 192.168.1.5:443."
}

# The install's settings, when there is one.
read_settings() {
  installed=0
  project=''
  public_host=''
  edge_network=''
  if [ -f "$env_file" ]; then
    installed=1
    env_raw_clean "$env_file" || die "deploy/.env holds a NUL or a carriage return."
    local text
    text=$(cat "$env_file")
    project=$(printf '%s\n' "$text" | env_value COMPOSE_PROJECT_NAME)
    project=${project:-trioditis}
    public_host=$(printf '%s\n' "$text" | env_value PUBLIC_HOST)
    edge_network=$(printf '%s\n' "$text" | env_value INSTALL_EDGE_NETWORK)
  fi
}

# networks: "<id> <name> <internal> <bridge>" for each network of the project and each named one.
networks() {
  local ids name
  ids=$(docker network ls -q --filter "label=com.docker.compose.project=$project") || return 1
  for name in "${extra_networks[@]}"; do
    ids="$ids $(docker network inspect -f '{{.Id}}' "$name" 2>/dev/null)" || { echo "No Docker network $name." >&2; return 1; }
  done
  local id
  for id in $ids; do
    docker network inspect -f '{{.Id}} {{.Name}} {{.Internal}} {{index .Options "com.docker.network.bridge.name"}}' "$id" |
      awk '{ bridge = $4; if (bridge == "" || bridge == "<no") bridge = "br-" substr($1, 1, 12); print $1, $2, $3, bridge }'
  done | sort -u
}

# rules ALLOW MODE ID: the rule file's text. Every rule carries the fence's ID (a comment), so
# fence --check can tell the table that's loaded is this file's, not one left from before.
rules() {
  local allow=$1 mode=$2 id=$3 address=${1%:*} port=${1##*:}
  printf '# trioditis fence. Written by deploy/trioditis fence; removed by deploy/trioditis fence --remove.\n'
  printf '# project=%s\n# allow=%s\n# host=%s\n# mode=%s\n# id=%s\n' "${project:-}" "$allow" "${public_host:-}" "$mode" "$id"
  local drops=() line
  if [ "$mode" = all-bridges ]; then
    drops+=('iifname "br-*" oifname != "br-*" oifname != "docker0" drop')
    drops+=('iifname "docker0" oifname != "docker0" oifname != "br-*" drop')
  else
    local net_id name internal bridge
    while read -r net_id name internal bridge; do
      [ -n "$net_id" ] || continue
      printf '# network=%s %s %s %s\n' "$net_id" "$name" "$internal" "$bridge"
      [ "$internal" = true ] || drops+=("iifname \"$bridge\" oifname != \"$bridge\" drop")
    done <<<"$inventory"
  fi
  printf 'table inet %s\ndelete table inet %s\ntable inet %s {\n' "$table" "$table" "$table"
  printf '\tchain forward {\n\t\ttype filter hook forward priority -10; policy accept;\n'
  # Replies on connections that came in (the proxy's requests to the server) pass; a connection
  # the server opened itself, even one opened before the fence, doesn't.
  printf '\t\tct direction reply accept comment "fence:%s"\n' "$id"
  printf '\t\tip daddr %s tcp dport %s accept comment "fence:%s"\n' "$address" "$port" "$id"
  for line in "${drops[@]}"; do printf '\t\t%s comment "fence:%s"\n' "$line" "$id"; done
  printf '\t}\n}\n'
}

# Has the host's nftables service load the rule file at boot.
boot_load() {
  local conf=$1 rules_file=$2
  [ "$boot" = 1 ] || return 0
  local include="include \"$rules_file\""
  if [ -f "$conf" ] && grep -qxF "$include" "$conf"; then
    :
  else
    [ ! -f "$conf" ] || [ -e "$conf.trioditis-before-fence" ] || cp -p "$conf" "$conf.trioditis-before-fence"
    printf '%s\n' "$include" >>"$conf" || die "Couldn't add the rule file to $conf."
  fi
  if command -v systemctl >/dev/null && [ -d /run/systemd/system ]; then
    systemctl enable nftables >/dev/null 2>&1 || die "Couldn't enable the nftables service, which loads the fence at boot."
  fi
}

fence() {
  [ -n "$allow" ] || die "fence needs --allow <the proxy's IPv4 address>:<port>."
  if [ "$mode" = inventory ] && [ "$installed" = 0 ]; then
    die "There's no install here, so there are no networks of its to fence: use --all-bridges, or install first."
  fi
  if [ "$mode" = all-bridges ]; then
    # Every bridge on the host: refused while another project's containers are on it.
    local others
    # Containers with no project label count too, as "(no project)", which --also can name.
    local listing
    listing=$(docker ps -a --format '{{.Label "com.docker.compose.project"}}|{{.Names}}') || die "Couldn't list Docker's containers."
    others=$(printf '%s\n' "$listing" | awk -F'|' -v mine="${project:-}" -v also="$(printf '%s\n' "${also[@]}")" '
      BEGIN { n = split(also, list, "\n"); for (i = 1; i <= n; i++) named[list[i]] = 1 }
      NF == 0 { next }
      { p = ($1 == "" ? "(no project)" : $1) }
      !(mine != "" && p == mine) && !(p in named) { print p ": " $2 }')
    [ -z "$others" ] ||
      die "--all-bridges would fence these containers of other projects too: $(echo "$others" | tr '\n' ';' | sed 's/;$//; s/;/; /g'). Name each project with --also <project> if that's meant, or use the inventory form (no --all-bridges)."
  fi
  say "Holding the bridges"
  if [ "$installed" = 1 ]; then
    hold_activate || die "Couldn't hold the bridges. Run this again: until it succeeds, fence --check fails."
    local ids
    ids=$(docker ps -aq --filter "label=com.docker.compose.project=$project") || die "Couldn't list the project's containers."
    # shellcheck disable=SC2086 # one ID per word
    [ -z "$ids" ] || docker update --restart=no $ids >/dev/null || die "Couldn't take the containers' restart policy away."
  else
    [ -n "$(hold_state)" ] || marker_write "$(hold_file)" "state=active
since=$(date +%s)" || die "Couldn't write deploy/.bridge-hold."
  fi
  inventory=''
  if [ "$mode" = inventory ]; then
    inventory=$(networks) || die "Couldn't read the project's networks."
    [ -n "$inventory" ] || die "The project has no networks yet. Start it first, or use --all-bridges on a host where nothing else runs."
  fi
  say "Writing and loading the fence ($rules_file)"
  mkdir -p "$(dirname "$rules_file")"
  local text id
  id=$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')
  text=$(rules "$allow" "$mode" "$id")
  marker_write "$rules_file" "$text" || die "Couldn't write $rules_file."
  nft -f "$rules_file" || die "nftables refused the fence ($rules_file, above)."
  # The table as nftables holds it now, which fence --check compares the live one with.
  local loaded
  loaded=$(nft list table inet "$table") && [ -n "$loaded" ] || die "Couldn't read the fence back from nftables: run fence again."
  marker_write "$rules_file.loaded" "$loaded" || die "Couldn't record the loaded fence."
  boot_load "$boot_conf" "$rules_file"
  say "Fenced: only $allow is reachable from $([ "$mode" = all-bridges ] && echo 'every Docker bridge' || echo "project ${project}'s networks"). Check it with deploy/trioditis fence --check."
}

# rule_value KEY: a `# KEY=value` line's value in the rule file.
rule_value() { sed -n "s/^# $1=//p" "$rules_file" | head -1; }

# probe NETWORK TARGET [SERVERNAME]: "ok" when a whole HTTPS exchange with TARGET (address:port)
# completes from a throwaway container on NETWORK (any HTTP status), else why not.
probe() {
  docker image inspect "$node_image" >/dev/null 2>&1 || docker pull -q "$node_image" >/dev/null
  docker run --rm --network "$1" --log-driver none "$node_image" node -e "
    const [host, port] = process.argv[1].split(':')
    const req = require('node:https').request({ host, port: Number(port), servername: process.argv[2] || undefined,
      path: '/', method: 'GET', rejectUnauthorized: false, timeout: 6000 }, (res) => {
      res.resume(); res.on('end', () => { console.log('ok ' + res.statusCode); process.exit(0) })
    })
    req.on('timeout', () => { console.log('timed out'); process.exit(1) })
    req.on('error', (e) => { console.log(e.code || e.message); process.exit(1) })
    req.end()" "$2" "${3:-}" 2>/dev/null || true
}

check() {
  local problems=() message
  [ -f "$rules_file" ] || die "No fence here ($rules_file)."
  message=$(hold_check) || problems+=("$message")
  local allow mode id live want have
  allow=$(rule_value allow)
  mode=$(rule_value mode)
  id=$(rule_value id)
  # The table loaded must be the one this file holds: every one of its rules, with its ID (a fence
  # whose file was written but not loaded leaves an older table, or none).
  if live=$(nft list table inet "$table" 2>/dev/null); then
    want=$(grep -c "comment \"fence:$id\"" "$rules_file" || true)
    have=$(printf '%s\n' "$live" | grep -c "comment \"fence:$id\"" || true)
    # Every rule, with its ID, and the whole table exactly as fence loaded it: a rule changed in
    # place (a drop made an accept) differs from what was recorded.
    [ -n "$id" ] && [ "$want" -gt 0 ] && [ "$have" = "$want" ] && [ -f "$rules_file.loaded" ] &&
      [ "$live" = "$(cat "$rules_file.loaded")" ] ||
      problems+=("The fence's table that's loaded isn't the one fence wrote to $rules_file: run fence again.")
  else
    problems+=("The fence's table (inet $table) isn't loaded.")
  fi
  public_host=${public_host:-$(rule_value host)}
  if [ "$mode" = inventory ]; then
    local now net_id name internal bridge recorded
    now=$(networks) || die "Couldn't read the project's networks."
    while read -r net_id name internal bridge; do
      [ -n "$net_id" ] && [ "$internal" != true ] || continue
      recorded=$(sed -n "s/^# network=\([^ ]*\) $name .*/\1/p" "$rules_file" | head -1)
      [ "$recorded" = "$net_id" ] || problems+=("Network $name ($bridge) isn't fenced as it is now (the rule file has ${recorded:-no entry for it}): run fence again.")
    done <<<"$now"
  fi
  # Probes from each non-internal network of the project (with no install, there are none yet).
  if [ "$installed" = 1 ]; then
    local nets net answer
    nets=$(docker network ls -q --filter "label=com.docker.compose.project=$project" --filter driver=bridge) || die "Couldn't list the project's networks."
    for net in $nets $(for n in "${extra_networks[@]}"; do docker network inspect -f '{{.Id}}' "$n" 2>/dev/null; done); do
      [ "$(docker network inspect -f '{{.Internal}}' "$net")" != true ] || continue
      name=$(docker network inspect -f '{{.Name}}' "$net")
      answer=$(probe "$net" "$outside")
      case "$answer" in ok*) problems+=("From $name, $outside answered ($answer): the fence lets it out.") ;; esac
      answer=$(probe "$net" "$allow" "$public_host")
      case "$answer" in ok*) ;; *) problems+=("From $name, the proxy $allow didn't complete an HTTPS exchange (${answer:-no answer}).") ;; esac
    done
  fi
  if [ "${#problems[@]}" -gt 0 ]; then
    printf '%s\n' "${problems[@]}" >&2
    exit 1
  fi
  say "The fence holds: the bridges are held, the table is loaded, and only $allow is reachable$([ "$installed" = 1 ] && echo ', from each network of the project')."
}

remove() {
  nft delete table inet "$table" 2>/dev/null || true
  rm -f "$rules_file" "$rules_file.loaded"
  if [ -f "$boot_conf" ]; then
    local include="include \"$rules_file\"" tmp
    if grep -qxF "$include" "$boot_conf"; then
      tmp=$(mktemp "$boot_conf.XXXXXX")
      grep -vxF "$include" "$boot_conf" >"$tmp" || true
      chmod --reference="$boot_conf" "$tmp" 2>/dev/null || true
      mv -f "$tmp" "$boot_conf"
    fi
  fi
  say "The fence is gone. The bridges stay held until deploy/trioditis start-bridges."
}

main() {
  local action=fence
  allow=''
  mode=inventory
  also=()
  extra_networks=()
  rules_file=/etc/nftables.d/trioditis-fence.nft
  boot_conf=/etc/nftables.conf
  boot=1
  outside=1.1.1.1:443
  while [ $# -gt 0 ]; do
    case "$1" in
      --allow | --also | --network | --rules | --boot-conf | --outside) [ $# -ge 2 ] || die "$1 needs a value." ;;
    esac
    case "$1" in
      --allow) check_endpoint --allow "$2"; allow=$2; shift ;;
      --all-bridges) mode=all-bridges ;;
      --also) also+=("$2"); shift ;;
      --network) extra_networks+=("$2"); shift ;;
      --rules) rules_file=$2; shift ;;
      --boot-conf) boot_conf=$2; shift ;;
      --no-boot) boot=0 ;;
      --outside) check_endpoint --outside "$2"; outside=$2; shift ;;
      --check) action=check ;;
      --remove) action=remove ;;
      *) die "Unknown option: $1" ;;
    esac
    shift
  done
  [ "$(id -u)" = 0 ] || die "The fence changes the host's firewall: run it as root (sudo deploy/trioditis fence ...)."
  command -v nft >/dev/null || die "The fence needs nftables (nft)."
  read_settings
  [ -z "$edge_network" ] || extra_networks+=("$edge_network")
  # The checkout's files stay its owner's, so the commands run without sudo can use them.
  local owner
  owner=$(stat -c %u:%g "$here")
  case "$action" in
    fence) fence ;;
    check) check ;;
    remove) remove ;;
  esac
  chown "$owner" "$here/.bridge-hold" "$here/.operation.lock" 2>/dev/null || true
}

main "$@"
