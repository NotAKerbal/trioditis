#!/bin/sh
# deploy/trioditis update (deploy/install/update.sh), on a throwaway install in a git checkout of
# its own, with commits A (installed), B (the update) and C (Postgres 18). Its installer is a stub
# that records how it was run and sets TRIODITIS_VERSION to the checkout's commit, so nothing is
# built or started; the backups are real.
# - A commit with another Postgres major version is refused before anything changes: no marker,
#   no hold, the bridge container still there.
# - --to writes deploy/.update, holds the bridges (the bridge container is gone), backs up into
#   the directory given, records the backup once it opens with the install's key and
#   deploy/.last-backup names it, moves the checkout to B and runs B's installer with
#   --update-backup <that backup>; it ends at phase=installed with the hold still active.
# - Meanwhile deploy/trioditis up is refused. --finish refuses while a hold the update made is
#   still there, and clears the marker once it's lifted.
# - A backup deploy/.last-backup doesn't name: the version installed is started again (its
#   installer, without --update-backup), the hold the update made lifted, the marker cleared.
# - An install that fails leaves phase=installing with its backup; --resume runs the installer
#   again with that same backup and takes no other.
# - --cancel is refused once there's a backup, and otherwise starts the version installed again,
#   keeping a hold that was there before the update (held-before=yes).
# shellcheck disable=SC2015 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "deploy/trioditis update"
cp "$repo/deploy/scripts/lifecycle.sh" "$root/deploy/scripts/lifecycle.sh"
cp "$repo/deploy/install/update.sh" "$root/deploy/install/update.sh"
cat >"$root/deploy/install/install.sh" <<'EOF'
#!/bin/sh
# A stub installer: records its options, fails once if asked to, and sets the installed version.
here=$(cd "$(dirname "$0")/.." && pwd)
echo "$*" >>"$here/../install.log"
if [ -e "$here/../install.fail" ]; then rm -f "$here/../install.fail"; exit 1; fi
sed -i "s/^TRIODITIS_VERSION=.*/TRIODITIS_VERSION=$(git -C "$here/.." rev-parse HEAD)/" "$here/.env"
EOF
chmod +x "$root/deploy/install/install.sh" "$root/deploy/install/update.sh"
printf 'deploy/.env*\ndeploy/.update*\ndeploy/.bridge-hold*\ndeploy/.last-backup\ndeploy/.operation.lock\ninstall.log\ninstall.fail\n' >"$root/.gitignore"
git_() { git -C "$root" -c user.name=test -c user.email=test@example.invalid "$@"; }
git_ init -q
git_ add -A
git_ commit -qm A
a=$(git_ rev-parse HEAD)
echo b >"$root/deploy/b"
git_ add -A
git_ commit -qm B
b=$(git_ rev-parse HEAD)
sed -i 's|image: postgres:17|image: postgres:18|' "$root/deploy/compose/compose.yml"
git_ commit -qam C
c=$(git_ rev-parse HEAD)
# D: B without the bridge hold and update marker (as every commit before them).
git_ checkout -q "$b"
git_ rm -q deploy/scripts/lifecycle.sh
git_ commit -qm D
d=$(git_ rev-parse HEAD)
git_ checkout -q "$a"
echo "TRIODITIS_VERSION=$a" >>"$root/deploy/.env"
make_volume postgres
fill postgres 'echo 17 >/v/PG_VERSION'
make_volume convex
fill convex 'echo data >/v/file'
bridge() {
  docker run -d --name "$project-$1" --restart always --log-driver none \
    --label "com.docker.compose.project=$project" --label "com.docker.compose.service=$1" \
    --entrypoint sleep "$tool" 3600 >/dev/null
}
has_bridge() { [ -n "$(docker ps -aq --filter "name=^$project-bridge-whatsapp$")" ]; }
update_value() { sed -n "s/^$1=//p" "$root/deploy/.update"; }
backup_count() { find "$backups" -mindepth 1 -maxdepth 1 -type d -name "$project-*" | wc -l | tr -d ' '; }
installed() { sed -n 's/^TRIODITIS_VERSION=//p' "$root/deploy/.env"; }
# reset: back at A, nothing under way, the bridge running.
reset() {
  rm -rf "$root/deploy/.update" "$root/deploy/.bridge-hold" "$root/deploy/.last-backup" "$root/install.log"
  git_ checkout -q "$a"
  sed -i "s/^TRIODITIS_VERSION=.*/TRIODITIS_VERSION=$a/" "$root/deploy/.env"
  has_bridge || bridge bridge-whatsapp
}
reset

# Postgres 18: refused before anything changes.
trioditis update --to "$c" --backup-dir "$backups" >"$root/out" 2>&1 && check fail "a commit with another Postgres is refused" ||
  { grep -q 'Postgres 18' "$root/out" && check ok "a commit with another Postgres is refused" || check fail "a commit with another Postgres is refused ($(tail -1 "$root/out"))"; }
[ ! -e "$root/deploy/.update" ] && [ ! -e "$root/deploy/.bridge-hold" ] && has_bridge && [ "$(backup_count)" = 0 ] &&
  check ok "with no marker, no hold, no backup, the bridge untouched" || check fail "with nothing changed"

# A commit whose bundle can't keep the hold or the marker: refused before anything changes.
trioditis update --to "$d" --backup-dir "$backups" >"$root/out" 2>&1 && check fail "a commit without the bridge hold is refused" ||
  { grep -q "doesn't keep the bridge hold" "$root/out" && check ok "a commit without the bridge hold and update marker is refused" ||
    check fail "a commit without the bridge hold is refused ($(tail -1 "$root/out"))"; }
[ ! -e "$root/deploy/.update" ] && [ ! -e "$root/deploy/.bridge-hold" ] && has_bridge && [ "$(backup_count)" = 0 ] &&
  [ "$(git_ rev-parse HEAD)" = "$a" ] && check ok "with nothing changed" || check fail "with nothing changed"

# The update.
trioditis update --to "$b" --backup-dir "$backups" >"$root/out" 2>&1 && check ok "update --to succeeds" ||
  { check fail "update --to succeeds"; tail -5 "$root/out" >&2; }
backup=$(update_value backup)
[ "$(update_value phase)" = installed ] && [ "$(update_value from)" = "$a" ] && [ "$(update_value to)" = "$b" ] &&
  [ "$(update_value held-before)" = no ] && [ -d "$backup" ] && check ok "deploy/.update says installed, from A to B, with its backup" ||
  check fail "deploy/.update says installed ($(tr '\n' ' ' <"$root/deploy/.update" 2>/dev/null))"
[ "$(git_ rev-parse HEAD)" = "$b" ] && [ "$(installed)" = "$b" ] && check ok "the checkout and deploy/.env are at B" || check fail "the checkout and deploy/.env are at B"
[ "$(cat "$root/install.log")" = "--no-setup-link --update-backup $backup" ] && check ok "B's installer ran once, with --update-backup <the backup>" ||
  check fail "B's installer ran with --update-backup ($(cat "$root/install.log"))"
! has_bridge && grep -qx state=active "$root/deploy/.bridge-hold" && check ok "the bridges are held, with no container" || check fail "the bridges are held"
[ "$(sed -n 's/^path=//p' "$root/deploy/.last-backup")" = "$backup" ] && [ "$(sed -n 's/^version=//p' "$backup/backup.info")" = "$a" ] &&
  check ok "the backup is at A, and deploy/.last-backup names it" || check fail "the backup is at A, and deploy/.last-backup names it"
trioditis up -d >/dev/null 2>&1 && check fail "deploy/trioditis up is refused meanwhile" || check ok "deploy/trioditis up is refused meanwhile"
trioditis update --finish "$b" >/dev/null 2>&1 && check fail "--finish refuses while the update's hold is there" ||
  check ok "--finish refuses while the update's hold is there"
rm -f "$root/deploy/.bridge-hold"
trioditis update --finish "$b" >/dev/null 2>&1 && [ ! -e "$root/deploy/.update" ] && check ok "and clears the marker once it's lifted" ||
  check fail "and clears the marker once it's lifted"

# deploy/.last-backup can't be written (backup ignores that): the version installed starts again.
reset
mkdir "$root/deploy/.last-backup"
count=$(backup_count)
trioditis update --to "$b" --backup-dir "$backups" >"$root/out" 2>&1 && check fail "a backup .last-backup doesn't name fails the update" ||
  check ok "a backup .last-backup doesn't name fails the update"
[ "$(backup_count)" = $((count + 1)) ] && [ ! -e "$root/deploy/.update" ] && [ ! -e "$root/deploy/.bridge-hold" ] &&
  [ "$(git_ rev-parse HEAD)" = "$a" ] && [ "$(cat "$root/install.log")" = "--no-setup-link" ] &&
  check ok "A is started again by its own installer, the marker and the update's hold gone" ||
  check fail "A is started again ($(cat "$root/install.log" 2>/dev/null); $(ls -a "$root/deploy" | tr '\n' ' '))"
rmdir "$root/deploy/.last-backup"

# The backup's record (deploy/.last-backup) can't be flushed to disk: the update never records the
# backup, starts the version installed again, and clears the marker.
reset
mkdir -p "$root/nosync"
{
  echo '#!/bin/sh'
  # Only inside the update's backup step (which alone runs with TRIODITIS_UPDATE_BACKUP=1).
  echo "[ \"\${TRIODITIS_UPDATE_BACKUP:-}\" != 1 ] || for a; do [ \"\$a\" != \"$root/deploy\" ] || exit 1; done"
  echo 'PATH=/usr/bin:/bin exec sync "$@"'
} >"$root/nosync/sync"
chmod +x "$root/nosync/sync"
PATH="$root/nosync:$PATH" trioditis update --to "$b" --backup-dir "$backups" >"$root/out" 2>&1 &&
  check fail "an update whose backup record can't be flushed fails" ||
  { [ ! -e "$root/deploy/.update" ] && [ "$(git_ rev-parse HEAD)" = "$a" ] && [ "$(cat "$root/install.log")" = "--no-setup-link" ] &&
    check ok "an update whose backup record can't be flushed fails, never records it, and starts the version installed" ||
    check fail "an update whose backup record can't be flushed ($(tail -1 "$root/out"))"; }

# An install that fails, then --resume.
reset
touch "$root/install.fail"
trioditis update --to "$b" --backup-dir "$backups" >"$root/out" 2>&1 && check fail "a failed install fails the update" || check ok "a failed install fails the update"
backup=$(update_value backup)
count=$(backup_count)
[ "$(update_value phase)" = installing ] && [ -d "$backup" ] && grep -qx state=active "$root/deploy/.bridge-hold" &&
  check ok "it stays at phase=installing, with its backup, the bridges held" || check fail "it stays at phase=installing"
trioditis start >/dev/null 2>&1 && check fail "deploy/trioditis start is refused meanwhile" || check ok "deploy/trioditis start is refused meanwhile"
# A backup taken meanwhile (by hand, or a restore's own copy of the server first) leaves
# deploy/.last-backup naming the update's, which --resume and --update-backup check.
cp "$root/deploy/.last-backup" "$root/last.before"
trioditis backup "$backups" >/dev/null 2>&1
count=$(backup_count)
cmp -s "$root/deploy/.last-backup" "$root/last.before" && check ok "a backup taken meanwhile leaves deploy/.last-backup naming the update's" ||
  check fail "a backup taken meanwhile leaves deploy/.last-backup naming the update's ($(cat "$root/deploy/.last-backup"))"
trioditis update --cancel >/dev/null 2>&1 && check fail "--cancel is refused once there's a backup" || check ok "--cancel is refused once there's a backup"
trioditis update --to "$b" --resume >"$root/out" 2>&1 && check ok "--resume succeeds" || { check fail "--resume succeeds"; tail -3 "$root/out" >&2; }
[ "$(backup_count)" = "$count" ] && [ "$(tail -1 "$root/install.log")" = "--no-setup-link --update-backup $backup" ] &&
  [ "$(update_value phase)" = installed ] && check ok "with the same backup, and no other taken" || check fail "with the same backup ($(cat "$root/install.log"))"

# --cancel before the backup, with a hold from before the update.
reset
printf 'state=active\nsince=1\n' >"$root/deploy/.bridge-hold"
printf 'from=%s\nto=%s\nheld-before=yes\nphase=backing-up\n' "$a" "$b" >"$root/deploy/.update"
trioditis update --cancel >/dev/null 2>&1 && [ ! -e "$root/deploy/.update" ] && grep -qx state=active "$root/deploy/.bridge-hold" &&
  [ "$(cat "$root/install.log")" = "--no-setup-link" ] && check ok "--cancel starts A again, keeping the hold from before" ||
  check fail "--cancel starts A again, keeping the hold from before"

# A hold from before the update is the caller's: held-before=yes, and --finish leaves it.
reset
docker rm -f "$project-bridge-whatsapp" >/dev/null
printf 'state=active\nsince=1\n' >"$root/deploy/.bridge-hold"
trioditis update --to "$b" --backup-dir "$backups" >/dev/null 2>&1 && [ "$(update_value held-before)" = yes ] &&
  check ok "a hold that was there is recorded (held-before=yes)" || check fail "a hold that was there is recorded"
trioditis update --finish "$b" >/dev/null 2>&1 && [ ! -e "$root/deploy/.update" ] && grep -qx state=active "$root/deploy/.bridge-hold" &&
  check ok "and --finish leaves it held" || check fail "and --finish leaves it held"

finish
