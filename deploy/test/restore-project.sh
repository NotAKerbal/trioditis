#!/bin/sh
# deploy/trioditis restore into another Compose project (--project), holding the bridges
# (--hold-bridges), with install.sh options after `--`, as a server moving to another host (and
# back) does it. A stub installer records how it was run and whether the bridge hold was there.
# - Onto a checkout with no install, with the key file: --project B restores project A's backup
#   into B's volumes (B_<volume>, the backup's contents), deploy/.env names B, the installer gets
#   the options after `--`, and A's volumes are untouched. A target project that already has a
#   volume of one of those names is refused, nothing changed.
# - Onto an existing install of B, without --keys: a backup of A is refused unless --project
#   names B; with it, it restores into B's volumes, and the recovery backup made first opens
#   with B's own key. --project naming another project than the install's is refused.
# - --hold-bridges: the hold is written before anything else (with no install, without touching
#   Docker), every bridge container of the install is gone before the installer runs, no bridge
#   container exists after, and the hold stays.
# - Options that would leave the restore unfinished (--prepare-only) are refused.
# shellcheck disable=SC2015 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "restore into another project, holding the bridges"
cp "$repo/deploy/scripts/lifecycle.sh" "$root/deploy/scripts/lifecycle.sh"
env_file="$root/deploy/.env"
other="${project}x"
git_() { git -c user.name=test -c user.email=test@example.com -c init.defaultBranch=main -C "$1" "$2" "$@"; }
gitc() { dir=$1; shift; git -c user.name=test -c user.email=test@example.com -c init.defaultBranch=main -C "$dir" "$@"; }

# Real key pairs (the key file's are derived to check them).
docker image inspect "$node_image" >/dev/null 2>&1 || docker pull -q "$node_image" >/dev/null
docker run --rm --network none --log-driver none "$node_image" node -e "
  const { generateKeyPairSync } = require('node:crypto')
  for (const name of ['BRIDGE', 'AGENT_ACCESS']) {
    const { publicKey, privateKey } = generateKeyPairSync('x25519')
    console.log(name + '_PUBLIC_KEY=' + publicKey.export({ format: 'der', type: 'spki' }).subarray(-32).toString('base64url'))
    console.log(name + '_PRIVATE_KEY=' + privateKey.export({ format: 'der', type: 'pkcs8' }).subarray(-32).toString('base64url'))
  }" >"$root/pairs"
grep -vE '^(BRIDGE|AGENT_ACCESS)_(PUBLIC|PRIVATE)_KEY=' "$env_file" >"$root/env"
cat "$root/pairs" >>"$root/env"

# The stub installer: its options, and whether the hold was there and any bridge container
# existed when it ran.
cat >"$root/deploy/install/install.sh" <<'EOF'
#!/bin/sh
deploy=$(cd "$(dirname "$0")/.." && pwd)
project=$(sed -n 's/^COMPOSE_PROJECT_NAME=//p' "$deploy/.env")
held=no
[ ! -e "$deploy/.bridge-hold" ] || held=$(sed -n 's/^state=//p' "$deploy/.bridge-hold")
bridges=$(docker ps -aq --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=bridge-whatsapp | wc -l)
echo "$* held=$held bridges=$bridges" >>"$deploy/../installs"
if [ -e "$deploy/../fail-after-postgres" ]; then
  rm -f "$deploy/../fail-after-postgres"
  docker create --name "$project-postgres-1" --label "com.docker.compose.project=$project" \
    --label com.docker.compose.service=postgres --entrypoint true alpine/socat:1.8.0.3@sha256:beb4a68d9e4fe6b0f21ea774a0fde6c31f580dde6368939ed70100c5385b015e >/dev/null
  exit 1
fi
[ ! -e "$deploy/../exit-unsettled" ] || exit 0
sed -i '/^RESTORE_PENDING=/d' "$deploy/.env"
rm -f "$deploy/.restore-settle"
EOF
chmod +x "$root/deploy/install/install.sh"
printf '/deploy/.env*\n/deploy/.operation.lock\n/deploy/.last-backup\n/deploy/.restore-settle*\n/deploy/.bridge-hold*\n/deploy/.update*\n/installs\n/pairs\n/env\n/out\n/before-*\n/fail-after-postgres\n/exit-unsettled\n' >"$root/.gitignore"
gitc "$root" init -q
gitc "$root" add -A
gitc "$root" commit -qm one
v1=$(gitc "$root" rev-parse HEAD)
echo "TRIODITIS_VERSION=$v1" >>"$root/env"
cp "$root/env" "$env_file"
chmod 600 "$env_file"

make_volume postgres
make_volume bridge-whatsapp
fill postgres 'echo 17 >/v/PG_VERSION && echo rows >/v/one'
fill bridge-whatsapp 'echo session >/v/a'
contents() {
  docker run --rm --log-driver none -v "$1_postgres:/p:ro" -v "$1_bridge-whatsapp:/w:ro" --entrypoint sh "$tool" -c \
    'cd / && find p w | sort | while read -r f; do printf "%s " "$f"; [ -f "$f" ] && cat "$f" || echo; done'
}
as_backed_up=$(contents "$project")
run() { if "$@" >"$root/out" 2>&1 </dev/null; then status=0; else status=$?; fi; }
trioditis backup "$backups" >/dev/null
b1=$(find "$backups" -mindepth 1 -maxdepth 1 -type d ! -name '.*' | head -1)
trioditis keys export "$backups/keys" >/dev/null

# A second checkout of the same commit, with no install: the new host.
second=$(mktemp -d)
gitc "$root" clone -q "$root" "$second/c"
cp "$root/deploy/install/install.sh" "$second/c/deploy/install/install.sh"
cleanup_second() {
  docker ps -aq --filter "name=^$other" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker volume ls -q | grep "^$other" | xargs -r docker volume rm -f >/dev/null 2>&1 || true
  rm -rf "$second"
}
second_trioditis() { "$second/c/deploy/trioditis" "$@"; }

# Refused: an option that would leave the restore unfinished.
run second_trioditis restore --yes --keys "$backups/keys" --project "$other" "$b1" -- --prepare-only
[ "$status" = 2 ] && [ ! -e "$second/c/deploy/.env" ] && check ok "restore refuses --prepare-only after --" ||
  check fail "restore refuses --prepare-only after -- ($(tail -1 "$root/out"))"

# Refused before anything changes: installer help, or an option the installer doesn't take.
for extra in --help "--bogus" "--public-url" "--public-url --no-updater"; do
  # shellcheck disable=SC2086 # the options' words
  run second_trioditis restore --yes --keys "$backups/keys" --project "$other" "$b1" -- $extra
  [ "$status" = 2 ] && [ ! -e "$second/c/deploy/.env" ] && [ -z "$(docker volume ls -q --filter "label=com.docker.compose.project=$other")" ] &&
    check ok "restore refuses $extra after --, before anything changes" || check fail "restore refuses $extra after -- ($(tail -1 "$root/out"))"
done

# Refused: the target project already has a volume of one of those names.
docker volume create "${other}_postgres" >/dev/null
run second_trioditis restore --yes --keys "$backups/keys" --project "$other" "$b1"
docker volume rm -f "${other}_postgres" >/dev/null
[ "$status" != 0 ] && grep -q "already" "$root/out" && [ ! -e "$second/c/deploy/.env" ] &&
  check ok "into a project that already has one of its volumes, it's refused, nothing changed" ||
  check fail "into a project that already has one of its volumes, it's refused ($(tail -2 "$root/out"))"

# Onto the new host, into project B, holding the bridges, with options for this host.
run second_trioditis restore --yes --keys "$backups/keys" --project "$other" --hold-bridges "$b1" -- \
  --public-url https://chat.example.com --edge-network apps-chat --trusted-proxies 192.168.1.5/32
[ "$status" = 0 ] && [ "$(contents "$other")" = "$(echo "$as_backed_up" )" ] &&
  check ok "--project restores the backup into the other project's volumes" ||
  { check fail "--project restores the backup into the other project's volumes"; cat "$root/out" >&2; }
[ "$(sed -n 's/^COMPOSE_PROJECT_NAME=//p' "$second/c/deploy/.env")" = "$other" ] && grep -qx INSTALL_OWN_VOLUMES=1 "$second/c/deploy/.env" &&
  check ok "deploy/.env names the new project, and has the installer keep its volumes its own" ||
  check fail "deploy/.env names the new project, and has the installer keep its volumes its own"
[ "$(cat "$second/c/installs" 2>/dev/null)" = "--no-setup-link --public-url https://chat.example.com --edge-network apps-chat --trusted-proxies 192.168.1.5/32 held=active bridges=0" ] &&
  check ok "the installer gets the options after --, with the bridges held" ||
  check fail "the installer gets the options after --, with the bridges held ($(cat "$second/c/installs" 2>/dev/null))"
grep -qx state=active "$second/c/deploy/.bridge-hold" && check ok "and the hold stays" || check fail "and the hold stays"
[ "$(contents "$project")" = "$as_backed_up" ] && [ "$(docker volume ls -q --filter "label=com.docker.compose.project=$project" | wc -l)" = 2 ] &&
  check ok "the backup's own project's volumes are untouched" || check fail "the backup's own project's volumes are untouched"

# The existing install of B now takes a backup of A (the reverse of a move: the source's backup,
# restored into the install that's there), without --keys.
rm -f "$second/c/installs"
fill bridge-whatsapp 'echo newer >/v/a'
trioditis backup "$backups" >"$root/out"
b2=$(sed -n 's/^Backed up project [^ ]* to \(.*\) (archive\.enc.*/\1/p' "$root/out")
newer=$(contents "$project")
# A bridge container of B's, to be held.
docker run -d --name "$other-bridge" --restart always --log-driver none --label "com.docker.compose.project=$other" \
  --label com.docker.compose.service=bridge-whatsapp --entrypoint sleep "$tool" 3600 >/dev/null
rm -f "$second/c/deploy/.bridge-hold"
# A volume of B's name for a kind the backup has, but another project's (by its labels): never
# touched.
make_volume caddy-data
fill caddy-data 'echo cert >/v/c'
trioditis backup "$backups" >"$root/out"
b3=$(sed -n 's/^Backed up project [^ ]* to \(.*\) (archive\.enc.*/\1/p' "$root/out")
docker volume create --label com.docker.compose.project=intruder --label com.docker.compose.volume=caddy-data "${other}_caddy-data" >/dev/null
docker run --rm --log-driver none -v "${other}_caddy-data:/v" --entrypoint sh "$tool" -c 'echo theirs >/v/x'
run second_trioditis restore --yes --project "$other" --recovery-dir "$backups" "$b3"
[ "$status" != 0 ] && grep -q "isn't project $other's caddy-data volume" "$root/out" &&
  [ "$(docker run --rm --log-driver none -v "${other}_caddy-data:/v:ro" --entrypoint cat "$tool" /v/x)" = theirs ] &&
  check ok "a volume of the target's name that's another project's (by its labels) is refused, untouched" ||
  check fail "a volume of the target's name that's another project's is refused, untouched ($(tail -2 "$root/out"))"
docker volume rm -f "${other}_caddy-data" >/dev/null
# One the backup doesn't hold at all (Telegram's, which an install with Telegram on would mount),
# under B's name but another project's.
docker volume create --label com.docker.compose.project=intruder --label com.docker.compose.volume=bridge-telegram "${other}_bridge-telegram" >/dev/null
run second_trioditis restore --yes --project "$other" --recovery-dir "$backups" "$b2"
[ "$status" != 0 ] && grep -q "${other}_bridge-telegram" "$root/out" && check ok "any volume of the bundle under the target's name that's another project's is refused" ||
  check fail "any volume of the bundle under the target's name that's another project's is refused ($(tail -2 "$root/out"))"
docker volume rm -f "${other}_bridge-telegram" >/dev/null
# A kind of volume this bundle doesn't have (archive_postgres would make B_archive_postgres).
make_volume archive_postgres
trioditis backup "$backups" >"$root/out"
b4=$(sed -n 's/^Backed up project [^ ]* to \(.*\) (archive\.enc.*/\1/p' "$root/out")
run second_trioditis restore --yes --project "$other" --recovery-dir "$backups" "$b4"
[ "$status" != 0 ] && grep -q "isn't one of this bundle's" "$root/out" && ! docker volume inspect "${other}_archive_postgres" >/dev/null 2>&1 &&
  check ok "a volume kind this bundle doesn't have isn't restored into another project" ||
  check fail "a volume kind this bundle doesn't have isn't restored into another project ($(tail -2 "$root/out"))"
docker volume rm -f "${project}_archive_postgres" "${project}_caddy-data" >/dev/null
run second_trioditis restore --yes "$b2"
[ "$status" != 0 ] && grep -q -- "--project $other" "$root/out" && check ok "a backup of another project needs --project naming this install's" ||
  check fail "a backup of another project needs --project naming this install's ($(tail -1 "$root/out"))"
run second_trioditis restore --yes --project somethingelse "$b2"
[ "$status" != 0 ] && grep -q "can only be into it" "$root/out" && check ok "--project naming another project than the install's is refused" ||
  check fail "--project naming another project than the install's is refused ($(tail -1 "$root/out"))"
touch "$root/before-recovery"
sleep 1
run second_trioditis restore --yes --project "$other" --hold-bridges --recovery-dir "$backups" "$b2"
[ "$status" = 0 ] && [ "$(contents "$other")" = "$newer" ] && check ok "with --project, an existing install takes the other project's backup" ||
  { check fail "with --project, an existing install takes the other project's backup"; cat "$root/out" >&2; }
[ -z "$(docker ps -aq --filter "name=^$other-bridge$")" ] && grep -q 'held=active bridges=0' "$second/c/installs" 2>/dev/null &&
  check ok "--hold-bridges removed the install's bridge container before the installer ran" ||
  check fail "--hold-bridges removed the install's bridge container before the installer ran ($(cat "$second/c/installs" 2>/dev/null))"
recovery=$(find "$backups" -mindepth 1 -maxdepth 1 -type d -name "$other-*" -newer "$root/before-recovery" | head -1)
if [ -n "$recovery" ]; then
  id=$(sed -n 's/^id=//p' "$recovery/backup.info")
  BACKUP_KEY=$(sed -n 's/^BACKUP_KEY=//p' "$second/c/deploy/.env") BACKUP_CONTEXT="$id/settings" \
    docker run --rm -i --network none --log-driver none -e BACKUP_KEY -e BACKUP_CONTEXT \
    "$node_image" node --input-type=module -e "$(cat "$scripts/backup-crypt.mjs")" decrypt <"$recovery/secrets.env.enc" |
    grep -qx "COMPOSE_PROJECT_NAME=$other" && check ok "its recovery backup, made first, opens with its own key" ||
    check fail "its recovery backup, made first, opens with its own key"
else
  check fail "its recovery backup, made first, opens with its own key (none found)"
fi
# B keeps its volumes its own (INSTALL_OWN_VOLUMES=1). A backup of B's own from before it did (the
# setting taken out for it): restoring it is refused while a volume of the bundle under B's name
# is another project's, even one the backup doesn't hold, and that volume is untouched; once it's
# gone, the restore goes ahead and B still keeps its volumes its own.
sed -i '/^INSTALL_OWN_VOLUMES=/d' "$second/c/deploy/.env"
run second_trioditis backup "$backups"
b5=$(sed -n 's/^Backed up project [^ ]* to \(.*\) (archive\.enc.*/\1/p' "$root/out")
echo INSTALL_OWN_VOLUMES=1 >>"$second/c/deploy/.env"
docker volume create --label com.docker.compose.project=intruder --label com.docker.compose.volume=bridge-telegram "${other}_bridge-telegram" >/dev/null
docker run --rm --log-driver none -v "${other}_bridge-telegram:/v" --entrypoint sh "$tool" -c 'echo theirs >/v/x'
run second_trioditis restore --yes --recovery-dir "$backups" "$b5"
[ -n "$b5" ] && [ "$status" != 0 ] && grep -q "${other}_bridge-telegram" "$root/out" &&
  [ "$(docker run --rm --log-driver none -v "${other}_bridge-telegram:/v:ro" --entrypoint cat "$tool" /v/x)" = theirs ] &&
  check ok "on an install that keeps its volumes its own, a backup of its own without the setting is refused over another project's volume, untouched" ||
  check fail "on an install that keeps its volumes its own, a backup of its own without the setting is refused over another project's volume ($(tail -2 "$root/out"))"
docker volume rm -f "${other}_bridge-telegram" >/dev/null
rm -f "$second/c/installs" "$second/c/deploy/.bridge-hold"
run second_trioditis restore --yes --recovery-dir "$backups" "$b5"
[ "$status" = 0 ] && grep -qx INSTALL_OWN_VOLUMES=1 "$second/c/deploy/.env" &&
  check ok "once it's gone, that backup restores, and the install still keeps its volumes its own" ||
  { check fail "once it's gone, that backup restores, and the install still keeps its volumes its own"; tail -5 "$root/out" >&2; }
# A third host: the restore's installer is cut off after it started Postgres. The same command run
# again only runs the installer (the data and settings are the backup's already), rather than
# refusing its own container.
third=$(mktemp -d)
gitc "$root" clone -q "$root" "$third/c"
cp "$root/deploy/install/install.sh" "$third/c/deploy/install/install.sh"
third_project="${project}y"
touch "$third/c/fail-after-postgres"
run "$third/c/deploy/trioditis" restore --yes --keys "$backups/keys" --project "$third_project" "$b1" -- --no-updater
first_status=$status
# Run again, now holding the bridges: the hold is in place before the installer runs.
run "$third/c/deploy/trioditis" restore --yes --keys "$backups/keys" --project "$third_project" --hold-bridges "$b1" -- --no-updater
[ "$first_status" != 0 ] && [ "$status" = 0 ] && [ "$(wc -l <"$third/c/installs")" = 2 ] && [ ! -e "$third/c/deploy/.restore-settle" ] &&
  [ "$(tail -1 "$third/c/installs")" = "--no-setup-link --no-updater held=active bridges=0" ] &&
  [ "$(contents "$third_project")" = "$as_backed_up" ] &&
  check ok "a restore cut off after its installer started Postgres finishes when run again, by running only the installer" ||
  check fail "a restore cut off after its installer started Postgres finishes when run again ($(tail -2 "$root/out"))"
# An installer that exits 0 without settling the restored sends doesn't count as a restore done.
docker ps -aq --filter "label=com.docker.compose.project=$third_project" | xargs -r docker rm -f >/dev/null
docker volume ls -q --filter "label=com.docker.compose.project=$third_project" | xargs -r docker volume rm -f >/dev/null
rm -rf "$third/c/deploy/.env" "$third/c/deploy/.restore-settle" "$third/c/installs"
touch "$third/c/exit-unsettled"
run "$third/c/deploy/trioditis" restore --yes --keys "$backups/keys" --project "$third_project" "$b1"
[ "$status" != 0 ] && grep -q "didn't finish settling" "$root/out" && check ok "an installer that exits without settling fails the restore" ||
  check fail "an installer that exits without settling fails the restore ($(tail -1 "$root/out"))"
docker ps -aq --filter "label=com.docker.compose.project=$third_project" | xargs -r docker rm -f >/dev/null
docker volume ls -q --filter "label=com.docker.compose.project=$third_project" | xargs -r docker volume rm -f >/dev/null
rm -rf "$third"
# What the installer does for such an install before Compose starts anything (claim_volumes,
# lifecycle.sh): every volume of the bundle not there yet is made with this project's labels, and
# one of another project's under its name stops it, untouched.
claim_project="${project}z"
docker volume create --label com.docker.compose.project=intruder --label com.docker.compose.volume=bridge-telegram \
  "${claim_project}_bridge-telegram" >/dev/null
claim() { here="$root/deploy" project=$claim_project sh -c '. "$1"; claim_volumes' sh "$root/deploy/scripts/lifecycle.sh"; }
out=$(claim) && check fail "claim_volumes stops on another project's volume" ||
  { echo "$out" | grep -q "${claim_project}_bridge-telegram" && check ok "claim_volumes stops on another project's volume, naming it" ||
    check fail "claim_volumes stops on another project's volume, naming it ($out)"; }
docker volume rm -f "${claim_project}_bridge-telegram" >/dev/null
claim >/dev/null && [ "$(docker volume inspect -f '{{index .Labels "com.docker.compose.project"}}/{{index .Labels "com.docker.compose.volume"}}' "${claim_project}_bridge-telegram")" = "$claim_project/bridge-telegram" ] &&
  [ "$(docker volume ls -q --filter "label=com.docker.compose.project=$claim_project" | wc -l)" = "$(sed -n '/^volumes:/,$p' "$repo/deploy/compose/compose.yml" | grep -c '^  [A-Za-z0-9]')" ] &&
  check ok "and makes every volume of the bundle that isn't there, with this project's labels" ||
  check fail "and makes every volume of the bundle that isn't there, with this project's labels"
claim >/dev/null && check ok "and passes once they're all its own" || check fail "and passes once they're all its own"
docker volume ls -q --filter "label=com.docker.compose.project=$claim_project" | xargs -r docker volume rm -f >/dev/null
# The installer itself, for such an install, with another project's Postgres volume under its
# name (holding another Postgres version's data): it stops on whose the volume is, before it
# reads anything from it (the version it was made with included).
inst=$(mktemp -d)
mkdir -p "$inst/deploy"
cp -r "$repo/deploy/compose" "$repo/deploy/scripts" "$repo/deploy/install" "$inst/deploy/"
cp "$repo/deploy/trioditis" "$inst/deploy/trioditis"
inst_project="${project}w"
sed "s/^COMPOSE_PROJECT_NAME=.*/COMPOSE_PROJECT_NAME=$inst_project/" "$env_file" | grep -v '^INSTALL_OWN_VOLUMES=' >"$inst/deploy/.env"
echo INSTALL_OWN_VOLUMES=1 >>"$inst/deploy/.env"
chmod 600 "$inst/deploy/.env"
docker volume create --label com.docker.compose.project=intruder --label com.docker.compose.volume=postgres "${inst_project}_postgres" >/dev/null
docker run --rm --log-driver none -v "${inst_project}_postgres:/v" --entrypoint sh "$tool" -c 'echo 9 >/v/PG_VERSION'
run "$inst/deploy/install/install.sh" --no-setup-link --no-updater
[ "$status" != 0 ] && grep -q "isn't project $inst_project's postgres volume" "$root/out" && ! grep -q "Postgres 9" "$root/out" &&
  [ "$(docker volume ls -q --filter "label=com.docker.compose.project=$inst_project")" = "" ] &&
  check ok "the installer of such an install stops on another project's Postgres volume before reading it, making nothing" ||
  check fail "the installer of such an install stops on another project's Postgres volume before reading it ($(tail -2 "$root/out"))"
docker volume rm -f "${inst_project}_postgres" >/dev/null
rm -rf "$inst"
cleanup_second
finish
