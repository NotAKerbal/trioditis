#!/bin/sh
# A backup is published whole or not at all, encrypted, and without the server's keys: a cold
# backup (nothing running) works and starts nothing, its archive and secrets.env are encrypted
# with BACKUP_KEY (and open with it), and neither holds a private key or the backup key; one
# with no BACKUP_KEY is refused before anything is made; one whose name is taken (by a file, a directory or a symlink) goes to
# the next free name and leaves what was there alone; one whose rename silently does nothing
# (a stub mv that exits 0) fails instead of reporting success; one interrupted (SIGINT to
# its process group, as Ctrl-C sends) while the archive is streaming, or after it reserved
# its name, publishes nothing and leaves nothing behind (an interrupt while it makes its
# name's directory is held off, and one already there is never removed); one that can't run
# its last check on the private keys (grep failing, or the patterns not built), or can't
# copy the settings exactly (a lookup failing or wrong, or the second reader failing), or finds
# the lock held (taken before .env is even opened), publishes nothing; a NUL in deploy/.env
# is refused before it's read; one with a deploy/.env not in the form the installer writes (export,
# spaces around =, quoted values, a name twice, a carriage return) is refused before it
# makes anything; and secrets.env holds only the settings listed in deploy/install/env-names:
# no comment (even one quoting a private key), no unlisted setting (named, not shown), and,
# as a last check, no private key's value inside a listed one.
# shellcheck disable=SC2015,SC2143 # `cond && check ok || check fail`: check ok always succeeds
# shellcheck source=deploy/test/lib.sh
. "$(dirname "$0")/lib.sh"
make_install "backup publishes whole or not at all"
# A git checkout at the version deploy/.env says is installed, as an install is.
printf 'deploy/.env*\ndeploy/.operation.lock\ndeploy/.last-backup\n*.plain\nout\nenv.*\nsecrets.*\n' >"$root/.gitignore"
git -C "$root" init -q
git -C "$root" add -A
git -C "$root" -c user.name=test -c user.email=test@example.com commit -qm one
echo "TRIODITIS_VERSION=$(git -C "$root" rev-parse HEAD)" >>"$root/deploy/.env"
bk=$(private_value BRIDGE_PRIVATE_KEY)
ak=$(private_value AGENT_ACCESS_PRIVATE_KEY)

make_volume bridge-whatsapp
make_volume postgres
fill bridge-whatsapp 'echo one >/v/a'
fill postgres 'echo 17 >/v/PG_VERSION'

# Published entries in $backups, hidden ones (unpublished work) included.
entries() { ls -A "$backups"; }
# The published backup's secrets.env, decrypted to a file of its own; nothing if there's none.
secrets_of() {
  encrypted=$(find "$backups" -mindepth 2 -name secrets.env.enc | head -1)
  [ -n "$encrypted" ] || return 0
  decrypt "$encrypted" >"$root/secrets.of" && echo "$root/secrets.of"
}

# No BACKUP_KEY (an install from before backups were encrypted, until the installer runs
# again): refused before anything is made.
cp "$root/deploy/.env" "$root/env.with-key"
grep -v '^BACKUP_KEY=' "$root/env.with-key" >"$root/deploy/.env"
rm -rf "${backups:?}"
trioditis backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
cp "$root/env.with-key" "$root/deploy/.env"
[ "$status" != 0 ] && grep -q "has no BACKUP_KEY" "$root/out" && [ ! -e "$backups" ] &&
  check ok "without a BACKUP_KEY it's refused before anything is made" ||
  { check fail "without a BACKUP_KEY it's refused before anything is made"; cat "$root/out" >&2; }
mkdir -p "$backups"

if trioditis backup "$backups" >"$root/out" 2>&1; then status=0; else status=$?; fi
[ "$status" = 0 ] && check ok "a cold backup succeeds" || { check fail "a cold backup succeeds"; cat "$root/out" >&2; }
[ -z "$(docker ps -aq --filter "label=com.docker.compose.project=$project")" ] &&
  check ok "it starts nothing" || check fail "it starts nothing"
backup=$(find "$backups" -mindepth 1 -maxdepth 1 -type d ! -name '.*' | head -1)
[ -n "$backup" ] && [ "$(stat -c %a "$backup")" = 700 ] && [ "$(stat -c %a "$backup/archive.enc")" = 600 ] &&
  [ "$(stat -c %a "$backup/secrets.env.enc")" = 600 ] && [ "$(stat -c %a "$backup/backup.info")" = 600 ] &&
  [ "$(ls -A "$backup" | sort | tr '\n' ' ')" = "archive.enc backup.info secrets.env.enc " ] &&
  check ok "it's one 0700 directory holding archive.enc, secrets.env.enc and backup.info, all 0600" ||
  check fail "it's one 0700 directory holding archive.enc, secrets.env.enc and backup.info, all 0600"
# Both files are the encryption's (its header, not gzip's or a setting), and open with the key.
for file in archive.enc secrets.env.enc; do
  [ "$(head -c 19 "$backup/$file")" = trioditis-backup-v1 ] && decrypt "$backup/$file" >/dev/null &&
    check ok "$file is encrypted, and opens with BACKUP_KEY" || check fail "$file is encrypted, and opens with BACKUP_KEY"
done
grep -qx 'format=3' "$backup/backup.info" && grep -qx "project=$project" "$backup/backup.info" &&
  check ok "backup.info names the format and project" || check fail "backup.info names the format and project"
decrypt "$backup/secrets.env.enc" >"$root/secrets.plain"
# The .env's lines for the listed names, which is everything but the two private keys here.
expected=$(while IFS= read -r line; do
  grep -qxF "${line%%=*}" "$repo/deploy/install/env-names" && echo "$line"
done <"$root/deploy/.env" | sort)
[ "$(sort "$root/secrets.plain")" = "$expected" ] &&
  grep -q '^BRIDGE_PUBLIC_KEY=test-BRIDGE_PUBLIC_KEY$' "$root/secrets.plain" && ! grep -qF "$(private_value BACKUP_KEY)" "$root/secrets.plain" &&
  check ok "secrets.env is deploy/.env without the private keys and the backup key" ||
  check fail "secrets.env is deploy/.env without the private keys and the backup key"
# BSK's private half never; the trust marker's two settings always (gap 15).
grep -qx "TRIODITIS_BRIDGE_TRUST_ID=$(private_value TRIODITIS_BRIDGE_TRUST_ID)" "$root/secrets.plain" &&
  grep -qx 'TRIODITIS_BRIDGE_TRUST_GENERATION=2' "$root/secrets.plain" && grep -q '^BRIDGE_SIGNING_PUBLIC_KEY=' "$root/secrets.plain" &&
  ! grep -q '^BRIDGE_SIGNING_PRIVATE_KEY=' "$root/secrets.plain" && ! grep -qF "$(private_value BRIDGE_SIGNING_PRIVATE_KEY)" "$root/secrets.plain" &&
  check ok "secrets.env holds both trust marker settings and BSK's public half, never its private one" ||
  check fail "secrets.env holds both trust marker settings and BSK's public half, never its private one"
decrypt "$backup/archive.enc" | docker run --rm --log-driver none -i --entrypoint sh "$tool" -c '
  mkdir /x && tar -xf - -C /x && ! grep -rqF -e "$1" -e "$2" -e "$3" /x && grep -q "^created [0-9]" /x/trioditis-backup.manifest &&
    grep -q "^postgres 17$" /x/trioditis-backup.manifest' sh "$bk" "$ak" "$(private_value BACKUP_KEY)" &&
  check ok "the archive holds no key, and its manifest says when and which Postgres" ||
  check fail "the archive holds no key, and its manifest says when and which Postgres"
[ "$(entries | wc -l)" = 1 ] && check ok "nothing else is left in the directory" || check fail "nothing else is left in the directory"

# Installed from another commit than the checkout's (pulled, the installer not run yet): that
# version's restore reads only gzip, so the archive is gzip, format 2.
cp "$root/deploy/.env" "$root/env.installed"
sed -i 's/^TRIODITIS_VERSION=.*/TRIODITIS_VERSION=0000000000000000000000000000000000000001/' "$root/deploy/.env"
older_backups=$(mktemp -d)
trioditis backup "$older_backups" >"$root/out" 2>&1 && status=0 || status=$?
cp "$root/env.installed" "$root/deploy/.env"
older=$(find "$older_backups" -mindepth 1 -maxdepth 1 -type d | head -1)
[ "$status" = 0 ] && grep -qx 'format=2' "$older/backup.info" &&
  BACKUP_KEY=$(private_value BACKUP_KEY) decrypt "$older/archive.enc" | docker run --rm --log-driver none -i --entrypoint sh "$tool" -c \
    'mkdir /x && tar -xzf - -C /x && test -f /x/trioditis-backup.manifest' &&
  check ok "installed from another commit, it writes a gzip archive, format 2" ||
  { check fail "installed from another commit, it writes a gzip archive, format 2"; cat "$root/out" >&2; }
rm -rf "$older_backups"

# A destination inside the checkout is refused before anything is made there.
trioditis backup "$root/deploy/not-here/backups" >"$root/out" 2>&1 && status=0 || status=$?
[ "$status" != 0 ] && grep -q "Back up outside the checkout" "$root/out" && [ ! -e "$root/deploy/not-here" ] &&
  check ok "a destination inside the checkout is refused before it's made" ||
  { check fail "a destination inside the checkout is refused before it's made"; cat "$root/out" >&2; }

# The settings in the clear, and the keys' values the last check looks for, never reach the
# destination's filesystem: only encrypted files and backup.info are written there.
if command -v strace >/dev/null; then
  rm -rf "${backups:?}"/*
  strace -f -e trace=openat,creat,rename,renameat,renameat2 -o "$root/strace" "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 || true
  written=$(grep -E "\"$backups/[^\"]*\"" "$root/strace" | grep -E 'O_WRONLY|O_RDWR|O_CREAT|creat\(|rename' |
    grep -oE "\"$backups/[^\"]*\"" | sed 's|.*/||; s|"$||' | sort -u | tr '\n' ' ')
  case " $written " in
    *" secrets.env "* | *" .patterns "*) check fail "nothing in the clear is written to the destination (wrote: $written)" ;;
    *) check ok "nothing in the clear is written to the destination" ;;
  esac
  rm -rf "${backups:?}"/*
else
  echo "  skipped: strace isn't installed, so what reaches the destination isn't checked"
fi

# Every name it could take for the next two minutes is taken already: in turn by a file, a
# directory, and a symlink (to a file outside).
rm -rf "${backups:?}"/*
echo outside >"$root/outside"
now=$(date +%s)
for second in $(seq 0 120); do
  taken_name="$backups/$project-$(date -d "@$((now + second))" +%Y%m%d-%H%M%S)"
  case $((second % 3)) in
    0) echo keep >"$taken_name" ;;
    1) mkdir "$taken_name" && echo keep >"$taken_name/mine" ;;
    2) ln -s "$root/outside" "$taken_name" ;;
  esac
done
before_taken=$(find "$backups" -mindepth 1 | sort | while read -r entry; do stat -c '%n %F %s' "$entry"; done)
trioditis backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
taken=$(find "$backups" -mindepth 1 -maxdepth 1 -type d -name '*-2' | head -1)
[ "$status" = 0 ] && [ -n "$taken" ] && [ -f "$taken/archive.enc" ] && [ -f "$taken/secrets.env.enc" ] &&
  check ok "a taken name moves the backup to the next one" || check fail "a taken name moves the backup to the next one"
[ "$(find "$backups" -mindepth 1 ! -path "$taken" ! -path "$taken/*" | sort | while read -r entry; do stat -c '%n %F %s' "$entry"; done)" = "$before_taken" ] &&
  [ "$(cat "$root/outside")" = outside ] &&
  check ok "the file, directory and symlink at the taken names are untouched" ||
  check fail "the file, directory and symlink at the taken names are untouched"

# A rename that exits 0 and does nothing (as `mv --no-clobber` does on some versions when the
# name is taken) must not pass for a published backup.
rm -rf "${backups:?}"/*
mkdir -p "$root/stub"
printf '#!/bin/sh\nexit 0\n' >"$root/stub/mv"
chmod +x "$root/stub/mv"
PATH="$root/stub:$PATH" "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
[ "$status" != 0 ] && ! grep -q "Backed up" "$root/out" && [ -z "$(entries)" ] &&
  check ok "a rename that does nothing fails the backup and leaves nothing" ||
  { check fail "a rename that does nothing fails the backup and leaves nothing"; cat "$root/out" >&2; entries >&2; }

# Interrupted after reserving its name: a stub mv that ignores the interrupt and does nothing
# holds it there; the interrupt is acted on once mv returns.
rm -rf "${backups:?}"/*
printf '#!/bin/sh\ntrap "" INT\nsleep 3\nexit 0\n' >"$root/stub/mv"
# A background job starts with SIGINT ignored, which a terminal's Ctrl-C doesn't: reset here.
PATH="$root/stub:$PATH" setsid env --default-signal=INT "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 &
for _ in $(seq 600); do
  pgrep -f "^/bin/sh $root/stub/mv" >/dev/null && break
  sleep 0.1
done
stub=$(pgrep -f "^/bin/sh $root/stub/mv" | head -1)
if [ -n "$stub" ]; then
  /bin/kill -s INT -- "-$(ps -o pgid= -p "$stub" | tr -d ' ')"
  wait || true
  [ -z "$(entries)" ] && check ok "interrupted after reserving its name, it leaves nothing" ||
    check fail "interrupted after reserving its name, it leaves nothing ($(entries))"
else
  wait || true
  check fail "the backup was caught after reserving its name"
fi

# Interrupted while it makes its name's directory (a stub mkdir that takes a moment): the
# interrupt is held off there, so the directory is either made and recorded, or not made
# at all. Either way, no empty directory is left: a finished backup, or nothing.
rm -rf "${backups:?}"/*
rm -f "$root/stub/mv"
real_mkdir=$(command -v mkdir)
printf '#!/bin/sh\ntrap "" INT\n%s "$@" || exit\ncase "$*" in *%s-20*) sleep 3 ;; esac\n' "$real_mkdir" "$project" >"$root/stub/mkdir"
chmod +x "$root/stub/mkdir"
interrupt_at() { # $1: what the stub's command line has when it's to be interrupted
  PATH="$root/stub:$PATH" setsid env --default-signal=INT "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 &
  for _ in $(seq 600); do
    pgrep -f "^/bin/sh $root/stub/mkdir .*$1" >/dev/null && break
    sleep 0.1
  done
  stub=$(pgrep -f "^/bin/sh $root/stub/mkdir .*$1" | head -1)
  [ -z "$stub" ] || /bin/kill -s INT -- "-$(ps -o pgid= -p "$stub" | tr -d ' ')"
  wait || true
  [ -n "$stub" ]
}
if interrupt_at "$project-20"; then
  empty=$(find "$backups" -mindepth 1 -maxdepth 1 -type d -empty | wc -l)
  hidden=$(find "$backups" -mindepth 1 -maxdepth 1 -name '.*' | wc -l)
  [ "$empty" = 0 ] && [ "$hidden" = 0 ] && check ok "interrupted while making its directory, it leaves no empty one" ||
    check fail "interrupted while making its directory, it leaves no empty one ($(entries))"
else
  check fail "the backup was caught making its directory"
fi

# A directory already there at its name, empty, and an interrupt while it tries to make it
# (and fails): the directory isn't its to remove, and stays.
rm -rf "${backups:?}"/*
now=$(date +%s)
for second in $(seq 0 60); do mkdir "$backups/$project-$(date -d "@$((now + second))" +%Y%m%d-%H%M%S)"; done
printf '#!/bin/sh\ntrap "" INT\ncase "$*" in *%s-20[0-9]*[0-9]) sleep 3 ;; esac\nexec %s "$@"\n' "$project" "$real_mkdir" >"$root/stub/mkdir"
if interrupt_at "$project-20[0-9-]*[0-9]$"; then
  [ "$(find "$backups" -mindepth 1 -maxdepth 1 -type d -empty -name "$project-20*" ! -name '*-2' | wc -l)" = 61 ] &&
    check ok "an empty directory already at its name survives an interrupt" ||
    check fail "an empty directory already at its name survives an interrupt ($(find "$backups" -mindepth 1 -maxdepth 1 -type d -empty | wc -l) left)"
else
  check fail "the backup was caught trying its name"
fi
rm -f "$root/stub/mkdir"

# The lock is taken before deploy/.env is read: with it held, even a .env it would refuse
# gets the lock's answer.
rm -rf "${backups:?}"/*
cp "$root/deploy/.env" "$root/env.before-lock"
echo 'export BAD=1' >>"$root/deploy/.env"
sh -c 'exec 9>"$1" && flock 9 && exec sleep 30' sh "$root/deploy/.operation.lock" &
holder=$!
sleep 1
trioditis backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
kill "$holder" 2>/dev/null || true
wait "$holder" 2>/dev/null || true
cp "$root/env.before-lock" "$root/deploy/.env"
[ "$status" != 0 ] && grep -q "Another backup, install or change" "$root/out" && ! grep -q "isn't all in the form" "$root/out" &&
  check ok "it takes the lock before it reads deploy/.env" || { check fail "it takes the lock before it reads deploy/.env"; cat "$root/out" >&2; }

# Under the lock held elsewhere, the backup doesn't so much as open deploy/.env.
if command -v strace >/dev/null; then
  sh -c 'exec 9>"$1" && flock 9 && exec sleep 30' sh "$root/deploy/.operation.lock" &
  holder=$!
  sleep 1
  strace -f -e trace=openat -o "$root/strace" "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 || true
  kill "$holder" 2>/dev/null || true
  wait "$holder" 2>/dev/null || true
  ! grep -q "\"$root/deploy/.env\"" "$root/strace" && grep -q "Another backup, install or change" "$root/out" &&
    check ok "with the lock held elsewhere, it never opens deploy/.env" ||
    check fail "with the lock held elsewhere, it never opens deploy/.env ($(grep -c "\"$root/deploy/.env\"" "$root/strace") opens)"
else
  echo "  skipped: strace isn't installed, so whether it opens deploy/.env under the lock isn't checked"
fi

# A NUL in a value of deploy/.env: refused (the shell would drop it from what it reads),
# before anything is made.
rm -rf "${backups:?}"
cp "$root/deploy/.env" "$root/env.before-nul"
printf 'INSTALL_DOMAIN=box\000example\n' >>"$root/deploy/.env"
trioditis backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
cp "$root/env.before-nul" "$root/deploy/.env"
[ "$status" != 0 ] && grep -q "holds a NUL or a carriage return" "$root/out" && [ ! -e "$backups" ] &&
  check ok "a NUL in deploy/.env is refused before anything is made" || { check fail "a NUL in deploy/.env is refused before anything is made"; cat "$root/out" >&2; }
mkdir -p "$backups"

# The patterns for the last check not built (a shim that breaks the steps that build and
# count them): nothing is published.
real_grep=$(command -v grep)
printf '#!/bin/sh\ncase "$*" in *-vx*|"-c . "*) exit 2 ;; esac\nexec %s "$@"\n' "$real_grep" >"$root/stub/grep"
chmod +x "$root/stub/grep"
PATH="$root/stub:$PATH" "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
rm -f "$root/stub/grep"
[ "$status" != 0 ] && grep -q "Couldn't check secrets.env for the private keys" "$root/out" && [ -z "$(entries)" ] &&
  check ok "patterns that weren't built stop the backup" || { check fail "patterns that weren't built stop the backup"; cat "$root/out" >&2; }

# The last check, on the private keys' values: if it can't run (grep fails, here a stub that
# exits 2), nothing is published.
rm -rf "${backups:?}"/*
real_grep=$(command -v grep)
printf '#!/bin/sh\ncase "$*" in *-qFf*) exit 2 ;; esac\nexec %s "$@"\n' "$real_grep" >"$root/stub/grep"
chmod +x "$root/stub/grep"
PATH="$root/stub:$PATH" "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
rm -f "$root/stub/grep"
[ "$status" != 0 ] && grep -q "Couldn't check secrets.env for the private keys" "$root/out" && [ -z "$(entries)" ] &&
  check ok "a private-key check that can't run stops the backup" || { check fail "a private-key check that can't run stops the backup"; cat "$root/out" >&2; }

# Copying the settings into secrets.env with a lookup that fails: a grep that exits 2 on a
# whole-line name match (it isn't what decides what's kept, so the backup still holds it,
# with its value), then the parser's lookup of a value failing (sed exiting 2) or giving a
# wrong one (and exiting 0), then the second reader failing (awk exiting 2): each of the
# last three stops the backup, unpublished.
password=$(sed -n 's/^POSTGRES_PASSWORD=//p' "$root/deploy/.env")
copy_with_stub() {
  rm -rf "${backups:?}"/*
  real=$(command -v "$1")
  printf '#!/bin/sh\ncase "$*" in %s) %s ;; esac\nexec %s "$@"\n' "$2" "$3" "$real" >"$root/stub/$1"
  chmod +x "$root/stub/$1"
  PATH="$root/stub:$PATH" "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
  rm -f "$root/stub/$1"
}
copy_with_stub grep '*"-qx POSTGRES_PASSWORD"*' 'exit 2'
secrets=$(secrets_of)
[ "$status" = 0 ] && [ -n "$secrets" ] && [ "$(sed -n 's/^POSTGRES_PASSWORD=//p' "$secrets")" = "$password" ] &&
  check ok "a grep that fails on a setting's name doesn't leave it out" ||
  { check fail "a grep that fails on a setting's name doesn't leave it out"; cat "$root/out" >&2; }
for stub in "sed|*'s/^POSTGRES_PASSWORD=//p'*|exit 2|a lookup that fails" \
  "sed|*'s/^POSTGRES_PASSWORD=//p'*|echo wrong; exit 0|a lookup that gives the wrong value" \
  "awk|*want*|exit 2|a second reader that fails"; do
  IFS='|' read -r tool_name pattern action what <<EOF
$stub
EOF
  copy_with_stub "$tool_name" "$pattern" "$action"
  [ "$status" != 0 ] && grep -qE "Couldn't copy the settings|doesn't hold exactly the listed settings" "$root/out" && [ -z "$(entries)" ] &&
    check ok "$what, copying the settings, stops the backup" || { check fail "$what, copying the settings, stops the backup"; cat "$root/out" >&2; }
done

# A deploy/.env in forms Compose reads but the parser doesn't: each is refused before
# anything is made (not even the backup directory), and the server is left as it was.
cp "$root/deploy/.env" "$root/env.good"
# shellcheck disable=SC2016 # the ${…} is literal: it's what the parser must refuse
for form in "export BRIDGE_PRIVATE_KEY=$bk" "BRIDGE_PRIVATE_KEY = $bk" "BRIDGE_PRIVATE_KEY=\"$bk\"" \
  "BRIDGE_PRIVATE_KEY= \"$bk\"" "BRIDGE_PRIVATE_KEY=$bk" "$(printf 'BRIDGE_PRIVATE_KEY=%s\r' "$bk")" \
  'PUBLIC_HOST=a b' 'PUBLIC_HOST=${GATEWAY_SECRET}' 'PUBLIC_HOST=a#b'; do
  rm -rf "${backups:?}"
  # Each replaces its setting's line (a second BRIDGE_PRIVATE_KEY line, unchanged, is the
  # duplicate case).
  case "$form" in
    "BRIDGE_PRIVATE_KEY=$bk") cp "$root/env.good" "$root/deploy/.env" && echo "$form" >>"$root/deploy/.env" ;;
    *) { grep -v "^$(echo "$form" | sed 's/^export //; s/[ =].*//')=" "$root/env.good"; echo "$form"; } >"$root/deploy/.env" ;;
  esac
  trioditis backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
  shown=$(printf '%s' "$form" | tr '\r' '^' | sed "s/$bk/<key>/")
  [ "$status" != 0 ] && grep -qE "isn't all in the form the installer writes|holds a NUL or a carriage return" "$root/out" && [ ! -e "$backups" ] &&
    check ok "a .env with '$shown' is refused before anything is made" ||
    { check fail "a .env with '$shown' is refused before anything is made"; cat "$root/out" >&2; }
done
mkdir -p "$backups"

# What secrets.env holds: listed settings only.
backup_with() {
  rm -rf "${backups:?}"/*
  { cat "$root/env.good"; printf '%s\n' "$@"; } >"$root/deploy/.env"
  trioditis backup "$backups" >"$root/out" 2>&1 && status=0 || status=$?
  secrets=$(secrets_of)
}
no_private_in() { [ -n "$1" ] && ! grep -qF -e "$bk" -e "$ak" "$1"; }
backup_with "# BRIDGE_PRIVATE_KEY=$bk" '' 'OPERATOR_NOTE=keep-me'
[ "$status" = 0 ] && no_private_in "$secrets" && ! grep -q '^#\|^$\|OPERATOR_NOTE' "$secrets" &&
  check ok "secrets.env leaves out comments, blank lines and an unlisted setting" ||
  check fail "secrets.env leaves out comments, blank lines and an unlisted setting"
grep -q "Left out of secrets.env.*OPERATOR_NOTE" "$root/out" && ! grep -q "keep-me" "$root/out" &&
  check ok "the unlisted setting is named, not shown" || check fail "the unlisted setting is named, not shown"
[ "$(sort "$secrets")" = "$expected" ] &&
  check ok "secrets.env holds exactly the listed settings the .env has" || check fail "secrets.env holds exactly the listed settings the .env has"
backup_with "INSTALL_DOMAIN=example-$bk-example"
[ "$status" != 0 ] && grep -q "A private key's value is in another setting" "$root/out" && [ -z "$(entries)" ] &&
  check ok "a private key's value inside a listed setting stops the backup" ||
  { check fail "a private key's value inside a listed setting stops the backup"; cat "$root/out" >&2; }
cp "$root/env.good" "$root/deploy/.env"

# Interrupted while streaming: a large, incompressible volume keeps tar busy.
rm -rf "${backups:?}"/*
fill bridge-whatsapp 'head -c 600000000 /dev/urandom >/v/big'
# A background job starts with SIGINT ignored, which a terminal's Ctrl-C doesn't: reset here.
setsid env --default-signal=INT "$root/deploy/trioditis" backup "$backups" >"$root/out" 2>&1 &
for _ in $(seq 600); do
  part=$(find "$backups" -path '*/.*/archive.enc' -size +1M 2>/dev/null | head -1)
  [ -z "$part" ] || break
  sleep 0.1
done
# (docker may be on PATH as a wrapper that runs /usr/bin/docker, as under sg.)
streaming=$(pgrep -f "^(/usr/bin/)?docker run --rm --init --name $project-backup" | head -1)
if [ -n "$part" ] && [ -n "$streaming" ]; then
  /bin/kill -s INT -- "-$(ps -o pgid= -p "$streaming" | tr -d ' ')"
  wait || true
  [ -z "$(entries)" ] && check ok "an interrupted backup leaves nothing" || check fail "an interrupted backup leaves nothing ($(entries))"
  # Docker may still be removing it a moment after the backup has ended.
  for _ in $(seq 30); do
    [ -n "$(docker ps -aq --filter "name=^$project-backup")" ] || break
    sleep 1
  done
  [ -z "$(docker ps -aq --filter "name=^$project-backup")" ] &&
    check ok "its archive container is gone" || check fail "its archive container is gone"
else
  wait || true
  check fail "the backup was caught while streaming"
fi


# A backup run by hand goes as it always has: it makes no flush of its own, and paths with a
# newline in them are taken as before. An update's own backup (TRIODITIS_UPDATE_BACKUP=1, which
# deploy/install/update.sh sets) is flushed, files then filesystem (sync -f through a file, never
# opening a directory), and so is deploy/.last-backup, before it counts. A failed flush of the
# files fails it with deploy/.last-backup unchanged; a failed flush of deploy/ after
# .last-backup's rename fails it too (the record may already be the new one, and
# deploy/test/update-to.sh checks the update then never records the backup); and a path with a newline in it, as given or where it leads,
# is refused. A stub sync, first on PATH, records its calls, refuses to open any directory under
# the backups (as a disk whose directories can't be read would), fails sync -f with
# STUB_SYNCFS_FAIL, and fails to flush deploy/ with STUB_DEPLOY_SYNC_FAIL.
mkdir -p "$root/syncstub"
{
  echo '#!/bin/sh'
  echo "printf '%s\\n' \"\$*\" >>\"$root/sync.log\""
  echo '[ -z "${STUB_SYNCFS_FAIL:-}" ] || [ "$1" != -f ] || exit 1'
  echo "for a; do case \"\$a\" in \"$backups\"/*) [ ! -d \"\$a\" ] || exit 1 ;; \"$root/deploy\") [ -z \"\${STUB_DEPLOY_SYNC_FAIL:-}\" ] || exit 1 ;; esac; done"
  echo 'PATH=/usr/bin:/bin exec sync "$@"'
} >"$root/syncstub/sync"
chmod +x "$root/syncstub/sync"
published_in() { sed -n 's/^Backed up project [^ ]* to \(.*\) (archive\.enc.*/\1/p' "$1"; }
last_path() { sed -n 's/^path=//p' "$root/deploy/.last-backup"; }

spaced="$backups/My Backups/one more"
: >"$root/sync.log"
if PATH="$root/syncstub:$PATH" trioditis backup "$spaced" >"$root/spaced.out" 2>&1; then
  published=$(published_in "$root/spaced.out")
  [ -d "$published" ] && [ "$(last_path)" = "$published" ] && [ ! -s "$root/sync.log" ] &&
    check ok "a backup by hand into new nested directories with spaces works as before, with no sync call at all" ||
    check fail "a backup by hand into new nested directories with spaces ($(tr '\n' ';' <"$root/sync.log"))"
else
  check fail "a backup by hand into new nested directories with spaces succeeds ($(tail -2 "$root/spaced.out"))"
fi
: >"$root/sync.log"
if PATH="$root/syncstub:$PATH" TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$spaced" >"$root/spaced.out" 2>&1; then
  published=$(published_in "$root/spaced.out")
  [ -d "$published" ] && [ "$(last_path)" = "$published" ] && grep -qxF -- "-f $published/archive.enc" "$root/sync.log" &&
    check ok "an update's backup is flushed (files, then their filesystem) before .last-backup names it" ||
    check fail "an update's backup is flushed before .last-backup names it ($(tr '\n' ';' <"$root/sync.log"))"
else
  check fail "an update's backup into nested directories with spaces succeeds ($(tail -2 "$root/spaced.out"))"
fi
cp "$root/deploy/.last-backup" "$root/last.before.flush"
PATH="$root/syncstub:$PATH" STUB_SYNCFS_FAIL=1 TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$backups/flush fails/y" >/dev/null 2>&1 &&
  check fail "an update's backup whose flush fails fails" ||
  { cmp -s "$root/deploy/.last-backup" "$root/last.before.flush" &&
    check ok "an update's backup whose flush fails fails, and deploy/.last-backup still names the one before" ||
    check fail "an update's backup whose flush fails leaves deploy/.last-backup alone"; }
PATH="$root/syncstub:$PATH" STUB_DEPLOY_SYNC_FAIL=1 TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$backups/record fails" >/dev/null 2>&1 &&
  check fail "an update's backup whose record can't be flushed fails" ||
  check ok "an update's backup whose record can't be flushed (after its rename) fails"
# A backup by hand calls no sync at all (one could hang on a stalled network mount while the
# server is stopped).
: >"$root/sync.log"
if PATH="$root/syncstub:$PATH" STUB_SYNCFS_FAIL=1 trioditis backup "$backups/flush fails/x" >"$root/flush.out" 2>&1; then
  [ "$(last_path)" = "$(published_in "$root/flush.out")" ] && [ ! -s "$root/sync.log" ] && check ok "a backup by hand doesn't depend on a flush at all" ||
    check fail "a backup by hand doesn't depend on a flush at all"
else
  check fail "a backup by hand doesn't depend on a flush at all ($(tail -1 "$root/flush.out"))"
fi

# Beneath a directory that can be searched but not read, and into one that can be written but not
# read, an update's backup too.
mkdir "$backups/search-only" "$backups/write-only"
chmod 0311 "$backups/search-only"
chmod 0300 "$backups/write-only"
TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$backups/search-only/mine/backups" >"$root/perm.out" 2>&1 &&
  check ok "an update's backup beneath a directory that can be searched but not read succeeds" ||
  check fail "an update's backup beneath a search-only directory ($(tail -1 "$root/perm.out"))"
TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$backups/write-only" >"$root/perm.out" 2>&1 &&
  check ok "an update's backup into a destination that can be written but not read succeeds" ||
  check fail "an update's backup into a write-only destination ($(tail -1 "$root/perm.out"))"
chmod 0755 "$backups/search-only" "$backups/write-only"

# Paths with a newline: a backup by hand takes them as before; an update's backup refuses them,
# as given (the end included) or where they lead, with nothing published.
mid="$backups/My
Backups"
if trioditis backup "$mid" >"$root/mid.out" 2>&1 && [ -n "$(ls -A "$mid")" ]; then
  check ok "a backup by hand into a path with a newline in it works as before"
else
  check fail "a backup by hand into a path with a newline in it works as before ($(tail -1 "$root/mid.out"))"
fi
cp "$root/deploy/.last-backup" "$root/last.before"
TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$backups/ends-in-newline
" >/dev/null 2>&1 && check fail "an update's backup into a path ending in a newline is refused" ||
  { [ ! -e "$backups/ends-in-newline
" ] && [ ! -e "$backups/ends-in-newline" ] && check ok "an update's backup into a path ending in a newline is refused, nothing made" ||
    check fail "an update's backup into a path ending in a newline is refused, nothing made"; }
mkdir "$backups/trailing
" "$backups/trailing"
ln -s "$backups/trailing
" "$backups/to-trailing"
TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$backups/to-trailing" >/dev/null 2>&1 &&
  check fail "an update's backup through a link to a name ending in a newline is refused" ||
  { [ -z "$(ls -A "$backups/trailing
")" ] && [ -z "$(ls -A "$backups/trailing")" ] && cmp -s "$root/deploy/.last-backup" "$root/last.before" &&
    check ok "an update's backup through a link to a name ending in a newline is refused, nothing published in it or beside it" ||
    check fail "an update's backup through a link to a name ending in a newline is refused"; }
mkdir -p "$backups/physical" "$backups/logical/odd
dir/backup"
ln -s "$backups/logical/odd
dir" "$backups/dotdot-alias"
ln -s "$backups/physical" "$backups/dotdot-alias/link"
TRIODITIS_UPDATE_BACKUP=1 trioditis backup "$backups/dotdot-alias/link/../backup" >/dev/null 2>&1 &&
  check fail "an update's backup through a link and '..' into a newline path is refused" ||
  { [ -z "$(ls -A "$backups/logical/odd
dir/backup")" ] && cmp -s "$root/deploy/.last-backup" "$root/last.before" &&
    check ok "an update's backup through a link and '..' into a newline path is refused, nothing published there" ||
    check fail "an update's backup through a link and '..' into a newline path is refused"; }

# A link on the way that leads nowhere (a disk not mounted) stops mkdir, as it always has.
ln -s "$backups/not-mounted/backups" "$backups/offsite"
trioditis backup "$backups/offsite/server" >/dev/null 2>&1 && check fail "a destination through a link that leads nowhere fails" ||
  { [ ! -e "$backups/not-mounted" ] && check ok "a destination through a link that leads nowhere fails, nothing made where it points" ||
    check fail "a destination through a link that leads nowhere fails, nothing made where it points"; }
(cd "$backups" && trioditis backup missing/../offsite/server >/dev/null 2>&1) && check fail "and behind a name that isn't there and '..'" ||
  { [ ! -e "$backups/not-mounted" ] && check ok "and behind a name that isn't there and '..'" || check fail "and behind a name that isn't there and '..'"; }

finish
