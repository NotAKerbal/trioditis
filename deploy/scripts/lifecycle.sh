# shellcheck shell=sh
# The version of what these files promise (the bridge hold, the update marker, the installer's
# --update-backup): update --to installs only a commit whose lifecycle.sh says at least 1.
lifecycle_contract=1
# The bridge hold and the update marker, sourced by deploy/install/install.sh,
# deploy/install/update.sh and deploy/trioditis. Set `here` (the deploy directory) and `project`
# (the Compose project) before calling these. See docs/deploy.md, Holding the bridges.
#
# The bridge hold, deploy/.bridge-hold, keeps every bridge host's container from existing: a
# bridge host that runs can take in messages from its network at once, which a restore, an
# update or a move to another server would then lose or see twice. While the hold is there,
# nothing in the bundle creates or starts a bridge-* service; only `deploy/trioditis
# start-bridges` lifts it. It's written in a crash-safe order (hold_activate), and records
# `state=activating` until every bridge container is gone, then `state=active`.
#
# The update marker, deploy/.update, is `deploy/trioditis update --to`'s: from, to, held-before,
# backup and phase. While it's there, nothing starts the server but the update itself (and a
# restore).

# marker_value FILE KEY: KEY's value in FILE, a `key=value` file these write.
marker_value() {
  sed -n "s/^$2=//p" "$1" 2>/dev/null | head -1
}

# marker_write FILE TEXT: writes TEXT as FILE through a temp file beside it, flushed to disk
# before the rename, and the directory flushed after it, so a crash leaves the old file or the
# new one, never a half one, and the new one survives a power cut once this returns.
marker_write() {
  marker_tmp=$(mktemp "$1.XXXXXX") || return 1
  if ! { printf '%s\n' "$2" >"$marker_tmp" && sync "$marker_tmp" && mv -fT "$marker_tmp" "$1"; }; then
    rm -f "$marker_tmp"
    return 1
  fi
  # Not done until the directory is flushed too: a caller goes on to change things on the
  # strength of this record.
  sync "$(dirname "$1")" || return 1
}

# marker_remove FILE: removes FILE, and flushes the directory so the removal lasts too.
marker_remove() {
  rm -f "$1" || return 1
  sync "$(dirname "$1")" || return 1
}

hold_file() { printf '%s/.bridge-hold' "$here"; }

# hold_state: the hold's state (`activating` or `active`), or nothing when there's no hold. A
# hold file in any other form counts as `activating`, so it's finished rather than ignored.
hold_state() {
  [ -e "$(hold_file)" ] || return 0
  case "$(marker_value "$(hold_file)" state)" in
    active) echo active ;;
    *) echo activating ;;
  esac
}

# hold_bridge_containers: the IDs of every container of the project that runs a bridge host, in
# any state, by the service label Compose gives it. Fails when Docker's inventory can't be read:
# an inventory that failed is never taken for an empty one.
hold_bridge_containers() {
  hold_ps=$(docker ps -a --filter "label=com.docker.compose.project=$project" --format '{{.ID}} {{.Label "com.docker.compose.service"}}') ||
    return 1
  printf '%s\n' "$hold_ps" | awk '$2 ~ /^bridge-/ { print $1 }'
}

# hold_remove_containers: stops and removes every bridge container, after taking away its
# restart policy so nothing (a reboot, Docker restarting) brings one back meanwhile. Checked
# with Docker afterwards, not taken on trust.
hold_remove_containers() {
  hold_ids=$(hold_bridge_containers) || return 1
  [ -z "$hold_ids" ] || {
    # shellcheck disable=SC2086 # one ID per word
    docker update --restart=no $hold_ids >/dev/null 2>&1 || true
    # shellcheck disable=SC2086
    docker rm -f $hold_ids >/dev/null || return 1
  }
  hold_ids=$(hold_bridge_containers) || return 1
  [ -z "$hold_ids" ]
}

# hold_activate: holds the bridges, in the order that's safe whenever it's cut off: (1) every
# bridge container's restart policy off, so none comes back at boot; (2) the hold written as
# `activating` (flushed), so whatever takes the lock next finishes the job; (3) every bridge
# container stopped and removed; (4) the hold `active`. A hold already active is kept as it is.
hold_activate() {
  [ "$(hold_state)" != active ] || { hold_remove_containers; return; }
  hold_ids=$(hold_bridge_containers) || return 1
  # shellcheck disable=SC2086 # one ID per word
  [ -z "$hold_ids" ] || docker update --restart=no $hold_ids >/dev/null || return 1
  marker_write "$(hold_file)" "state=activating
since=$(date +%s)" || return 1
  hold_complete
}

# hold_complete: finishes an activation that was cut off after step (2): steps (3) and (4).
# Does nothing without a hold, and only checks there's no bridge container with an active one.
hold_complete() {
  case "$(hold_state)" in
    '') return 0 ;;
    active)
      hold_ids=$(hold_bridge_containers) || return 1
      [ -z "$hold_ids" ] || hold_remove_containers
      ;;
    *)
      hold_remove_containers || return 1
      hold_since=$(marker_value "$(hold_file)" since)
      marker_write "$(hold_file)" "state=active
since=${hold_since:-$(date +%s)}"
      ;;
  esac
}

# hold_check: whether the hold is active and the project has no bridge container in any
# state. Prints which, if not.
hold_check() {
  hold_now=$(hold_state)
  [ "$hold_now" = active ] || { echo "The bridge hold isn't active (${hold_now:-no hold})."; return 1; }
  hold_ids=$(hold_bridge_containers) || { echo "Couldn't list the project's containers."; return 1; }
  [ -z "$hold_ids" ] || { echo "The hold is active, but $(echo "$hold_ids" | wc -l | tr -d ' ') bridge container(s) exist."; return 1; }
}

update_file() { printf '%s/.update' "$here"; }

# claim_volumes: every volume the bundle defines (compose.yml's top-level volumes, whichever
# profiles are on) made this project's: one not there yet is made now with its labels, and one
# that is must have them. Fails, printing which, on the first that's another project's. For an
# install that keeps them its own (INSTALL_OWN_VOLUMES=1: install.sh). With `check`, only the
# volumes already there are checked, and none is made.
claim_volumes() {
  for claim_kind in $(sed -n '/^volumes:/,$p' "$here/compose/compose.yml" | sed -n 's/^  \([A-Za-z0-9][A-Za-z0-9_.-]*\):.*/\1/p'); do
    claim_volume="${project}_$claim_kind"
    if [ "${1:-}" = check ]; then
      # One read: a volume that isn't there is skipped, never made.
      claim_labels=$(docker volume inspect -f '{{index .Labels "com.docker.compose.project"}}/{{index .Labels "com.docker.compose.volume"}}' "$claim_volume" 2>/dev/null) ||
        continue
    else
      docker volume inspect "$claim_volume" >/dev/null 2>&1 ||
        docker volume create --label "com.docker.compose.project=$project" --label "com.docker.compose.volume=$claim_kind" "$claim_volume" >/dev/null ||
        { echo "Couldn't make the volume $claim_volume."; return 1; }
      claim_labels=$(docker volume inspect -f '{{index .Labels "com.docker.compose.project"}}/{{index .Labels "com.docker.compose.volume"}}' "$claim_volume") ||
        { echo "Couldn't read the volume $claim_volume."; return 1; }
    fi
    [ "$claim_labels" = "$project/$claim_kind" ] ||
      { echo "The volume $claim_volume on this Docker isn't project $project's $claim_kind volume (by its labels)."; return 1; }
  done
}
