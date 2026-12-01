#!/usr/bin/env bash
# Moves this install to another commit, for a host that manages it (such as a Trioditis v2
# server): `deploy/trioditis update ...` runs this, holding the install's lock. The in-app
# updater (deploy/updater) does the same job for a standalone server; this one is driven step by
# step by its caller, which decides when the new version counts as installed.
#
#   deploy/trioditis update --to <commit> --backup-dir <dir> [--images-from <tag> [--image-ids <file>]]
#   deploy/trioditis update --to <commit> --resume [--images-from <tag> [--image-ids <file>]]
#   deploy/trioditis update --finish <commit>
#   deploy/trioditis update --cancel
#
# --to writes deploy/.update (from, to, held-before, phase) before anything else; from then on
# nothing starts the server but this (deploy/trioditis's start commands and a plain install.sh
# refuse), until --finish, --cancel or a restore clears it. Then it holds the bridges
# (deploy/.bridge-hold, unless a hold was already there: held-before=yes), backs the server up
# with --keep-stopped into <dir>, and checks the backup: it opens with this install's
# BACKUP_KEY, it's from the version installed, and deploy/.last-backup names it. Only then is it
# recorded (backup=, phase=installing), the checkout moved to <commit> and its installer run with
# --update-backup <that backup> (and the prebuilt images, with --images-from). The bridges stay
# held throughout: a bridge host that ran could take in messages the backup doesn't have, and
# going back to the backup would lose them. It ends at phase=installed.
#
# The caller then checks the new version and, once it counts it as installed, runs
# `deploy/trioditis start-bridges` (unless held-before=yes) and `update --finish <commit>`. A
# backup that fails, or that deploy/.last-backup doesn't name, starts the version installed
# again (and lifts a hold this made) and clears the marker. --resume carries on after a failure
# or a crash: with no backup recorded it takes it again (nothing could start or write since);
# with one, it never takes another, and runs the install again. --cancel clears a marker with no
# backup recorded and starts the version installed again. Postgres opens only its own major
# version's data, so a commit with another is refused before anything changes.
#
# Everything is in functions and the last line calls main, so bash has read the whole file
# before the checkout moves under it.
set -euo pipefail

here=$(cd "$(dirname "$0")/.." && pwd)
root=$(cd "$here/.." && pwd)
env_file="$here/.env"

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

usage() {
  sed -n '7,10p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

# shellcheck source=deploy/scripts/env.sh
. "$here/scripts/env.sh"
# shellcheck source=deploy/scripts/lifecycle.sh
. "$here/scripts/lifecycle.sh"

# The lock deploy/trioditis took, on descriptor 9, which the backup and the installer this runs
# find already held and use as they are.
require_lock() {
  [ -e /dev/fd/9 ] && [ /dev/fd/9 -ef "$here/.operation.lock" ] ||
    die "Run this as deploy/trioditis update, which holds the install's lock."
}

read_settings() {
  env_raw_clean "$env_file" || die "deploy/.env holds a NUL or a carriage return."
  env_text=$(cat "$env_file")
  printf '%s\n' "$env_text" | env_check >/dev/null || die "deploy/.env isn't in the form the installer writes."
  project=$(printf '%s\n' "$env_text" | env_value COMPOSE_PROJECT_NAME)
  project=${project:-trioditis}
  installed=$(printf '%s\n' "$env_text" | env_value TRIODITIS_VERSION)
}

head_commit() { git -C "$root" rev-parse --verify --quiet 'HEAD^{commit}' 2>/dev/null || true; }
checkout_clean() { [ -z "$(git -C "$root" status --porcelain --untracked-files=no 2>/dev/null || echo dirty)" ]; }

# record KEY=VALUE...: deploy/.update with those keys set, the rest kept.
record() {
  local text pair key
  text=$(cat "$(update_file)" 2>/dev/null || true)
  for pair in "$@"; do
    key=${pair%%=*}
    text=$(printf '%s\n' "$text" | grep -v "^$key=" || true)
    text="$text${text:+$'\n'}$pair"
  done
  marker_write "$(update_file)" "$(printf '%s\n' "$text" | sed '/^$/d')" || die "Couldn't write deploy/.update."
}
field() { marker_value "$(update_file)" "$1"; }

# lifecycle_aware COMMIT: whether that commit's bundle keeps what an update relies on once the
# checkout is at it: the bridge hold, the update marker and the installer's --update-backup, which
# its deploy/scripts/lifecycle.sh promises with lifecycle_contract=1 or later. An older one would
# refuse the install and leave a server whose start commands ignore both.
lifecycle_aware() {
  local text version
  # Read whole, not piped into grep -q, which stops reading early (and pipefail would count that).
  text=$(git -C "$root" show "$1:deploy/scripts/lifecycle.sh" 2>/dev/null) || return 1
  version=$(printf '%s\n' "$text" | sed -n 's/^lifecycle_contract=\([0-9][0-9]*\)$/\1/p')
  [ -n "$version" ] && [ "$version" -ge 1 ]
}

# The Postgres major version a commit's bundle runs, and the one this install's data is from.
postgres_major_at() {
  local compose majors
  compose=$(git -C "$root" show "$1:deploy/compose/compose.yml" 2>/dev/null) || return 0
  majors=$(printf '%s\n' "$compose" | sed -n 's/^ *image: postgres:\([0-9][0-9]*\)[.-].*/\1/p')
  printf '%s\n' "${majors%%$'\n'*}"
}
data_postgres_major() {
  docker volume inspect "${project}_postgres" >/dev/null 2>&1 || return 0
  docker run --rm --log-driver none --network none -v "${project}_postgres:/v:ro" --entrypoint cat \
    alpine/socat:1.8.0.3@sha256:beb4a68d9e4fe6b0f21ea774a0fde6c31f580dde6368939ed70100c5385b015e /v/PG_VERSION 2>/dev/null || true
}

# start_installed: the version installed (the checkout is still at it) started again, as it
# was: the marker goes, a hold this update made is lifted, and its installer starts everything.
start_installed() {
  if [ "$(field held-before)" != yes ]; then
    marker_remove "$(hold_file)" || true
  fi
  marker_remove "$(update_file)" || die "Couldn't remove deploy/.update."
  say "Starting the version installed ($(head_commit | cut -c1-12)) again"
  "$here/install/install.sh" --no-setup-link ||
    die "The version installed didn't start again (above). Fix the cause and run deploy/install/install.sh."
}

# backup_step: the hold, then the backup, then its checks. Fails only by starting the version
# installed again; succeeds with backup= recorded.
backup_step() {
  local dir=$1 out published checked
  [ "$(head_commit)" = "$(field from)" ] ||
    die "The checkout isn't at $(field from), the version the update is from, so no backup is taken. Put it back (git checkout $(field from)) and run this again."
  say "Holding the bridges"
  if ! hold_activate; then
    say "Couldn't hold the bridges; nothing was backed up or changed."
    start_installed
    exit 1
  fi
  say "Backing up the server, then leaving it stopped"
  if ! out=$(TRIODITIS_UPDATE_BACKUP=1 "$here/trioditis" backup --keep-stopped "$dir" 2>&1); then
    printf '%s\n' "$out" >&2
    say "The backup failed (above), so nothing was updated."
    start_installed
    exit 1
  fi
  printf '%s\n' "$out"
  published=$(printf '%s\n' "$out" | sed -n 's/^Backed up project [^ ]* to \(.*\) (archive\.enc.*/\1/p')
  # The backup must open with this install's key and be from the version installed, and the
  # installer's database-image check reads deploy/.last-backup, which backup writes last and
  # doesn't check: all three, or the update doesn't go on.
  if [ -z "$published" ] || [ ! -d "$published" ] ||
    ! checked=$("$here/trioditis" backup-check "$published" 2>&1) ||
    [ "$(printf '%s\n' "$checked" | sed -n 's/^version=//p')" != "$(field from)" ] ||
    [ "$(marker_value "$here/.last-backup" path)" != "$published" ] ||
    [ "$(marker_value "$here/.last-backup" version)" != "$(field from)" ]; then
    printf '%s\n' "${checked:-}" >&2
    say "The backup isn't one the update can go back to (it doesn't open with this install's key, isn't from $(field from), or deploy/.last-backup doesn't name it), so nothing was updated."
    start_installed
    exit 1
  fi
  record "backup=$published" phase=installing
}

# install_step: the checkout at `to`, and its installer, with the bridges held.
install_step() {
  local to backup
  to=$(field to)
  backup=$(field backup)
  if [ "$(head_commit)" != "$to" ]; then
    checkout_clean || die "The checkout has local changes, so it wasn't moved to $to. The backup is in $backup; run this again once it's clean."
    git -C "$root" checkout --quiet --detach "$to" || die "Couldn't check out $to. The backup is in $backup; run this again."
  fi
  [ "$(head_commit)" = "$to" ] || die "The checkout isn't at $to after checking it out."
  # Until the caller counts it as installed, the bridges stay held, whatever happened since the
  # backup (a hold only start-bridges lifts, which refuses before phase=installed).
  if [ "$(field phase)" = installing ] && [ -z "$(hold_state)" ]; then
    hold_activate || die "Couldn't hold the bridges again. Run this again."
  fi
  say "Installing $(printf '%s' "$to" | cut -c1-12), with the bridges held"
  "$here/install/install.sh" --no-setup-link --update-backup "$backup" "${image_options[@]}" ||
    die "Installing $to failed (above). Run deploy/trioditis update --to $to --resume to try again, or go back with deploy/trioditis restore $backup."
  local message
  message=$(hold_check) || die "$message The installer should have kept every bridge host's container away; run this again."
  record phase=installed
  say "Installed $to, with the bridges held. Once it's checked: deploy/trioditis start-bridges$([ "$(field held-before)" != yes ] || echo ' (not this time: they were held before)'), then deploy/trioditis update --finish $to."
}

main() {
  local action='' to='' backup_dir='' resume=0 images_from='' image_ids=''
  image_options=()
  while [ $# -gt 0 ]; do
    case "$1" in
      --to | --backup-dir | --images-from | --image-ids | --finish) [ $# -ge 2 ] || usage ;;
    esac
    case "$1" in
      --to) to=$2; [ -n "$action" ] || action=to; shift ;;
      --backup-dir) backup_dir=$2; shift ;;
      --resume) resume=1 ;;
      --images-from) images_from=$2; shift ;;
      --image-ids) image_ids=$2; shift ;;
      --finish) action=finish; to=$2; shift ;;
      --cancel) action=cancel ;;
      *) usage ;;
    esac
    shift
  done
  [ -n "$action" ] || usage
  [ -z "$images_from" ] || image_options+=(--images-from "$images_from")
  [ -z "$image_ids" ] || image_options+=(--image-ids "$image_ids")
  [ -z "$to" ] || [[ "$to" =~ ^[0-9a-f]{40}$ ]] || die "--to and --finish take a full 40-character commit."
  require_lock
  read_settings
  # The bridge hold's activation, if one was cut off, is finished before anything else.
  hold_complete || die "Couldn't finish holding the bridges (deploy/.bridge-hold). Run this again."

  case "$action" in
    cancel)
      [ -e "$(update_file)" ] || die "No update is under way (no deploy/.update)."
      [ -z "$(field backup)" ] ||
        die "The update has its backup ($(field backup)), so it may have changed the data: finish it (--resume) or go back by restoring that backup."
      local cancelled
      cancelled=$(field to)
      start_installed
      say "The update to ${cancelled:-?} was called off."
      ;;
    finish)
      [ -e "$(update_file)" ] || { say "No update is under way; nothing to finish."; return 0; }
      [ "$(field to)" = "$to" ] || die "The update under way is to $(field to), not $to."
      [ "$(field phase)" = installed ] || die "The update to $to isn't installed yet (phase $(field phase)): run deploy/trioditis update --to $to --resume."
      [ "$(head_commit)" = "$to" ] && [ "$installed" = "$to" ] || die "The checkout or deploy/.env isn't at $to."
      if [ "$(field held-before)" != yes ] && [ -n "$(hold_state)" ]; then
        die "The bridges are still held: run deploy/trioditis start-bridges first, then this."
      fi
      marker_remove "$(update_file)" || die "Couldn't remove deploy/.update."
      say "The update to $to is done."
      ;;
    to)
      if [ -e "$(update_file)" ]; then
        [ "$resume" = 1 ] || die "An update is already under way (to $(field to)): carry on with --resume, or restore its backup."
        [ "$(field to)" = "$to" ] || die "The update under way is to $(field to), not $to."
      else
        [ "$resume" = 0 ] || die "No update is under way to resume (no deploy/.update)."
        [ -n "$backup_dir" ] || die "--to needs --backup-dir <directory outside the checkout>."
        git -C "$root" cat-file -e "$to^{commit}" 2>/dev/null || die "This checkout doesn't have $to: fetch it first."
        [ "$(head_commit)" = "$installed" ] ||
          die "The checkout ($(head_commit | cut -c1-12)) isn't the version installed ($(printf '%s' "$installed" | cut -c1-12)), so there's nothing to update from."
        checkout_clean || die "The checkout has local changes."
        lifecycle_aware "$to" ||
          die "$to's bundle doesn't keep the bridge hold and the update marker (deploy/scripts/lifecycle.sh, install.sh --update-backup), so it can't be installed this way. Nothing was changed."
        # Postgres opens only data from its own major version, and the bundle doesn't upgrade it in
        # place: a commit with another is for Postgres's own upgrade path, refused before anything
        # changes.
        local want have
        want=$(postgres_major_at "$to")
        have=$(data_postgres_major)
        [ -n "$want" ] || die "Can't tell which Postgres $to runs."
        [ -z "$have" ] || [ "$have" = "$want" ] ||
          die "$to runs Postgres $want, and this install's data is from Postgres $have, which it can't open. Nothing was changed."
        local held_before=no
        [ -z "$(hold_state)" ] || held_before=yes
        record "from=$installed" "to=$to" "held-before=$held_before" phase=backing-up
      fi
      # The journal as read must be on disk before anything acts on it: a retry after a power cut
      # mustn't go on from a record the disk doesn't have yet.
      sync "$(update_file)" "$here" || die "Couldn't flush deploy/.update to disk. Run this again."
      if [ -z "$(field backup)" ]; then
        [ -n "$backup_dir" ] || die "The update has no backup yet: pass --backup-dir <directory>."
        backup_step "$backup_dir"
      fi
      install_step
      ;;
  esac
}

main "$@"
