---
title: Managed by Another Server
description: Run a Trioditis server behind another server's edge, such as a Trioditis home server, which installs, updates and moves it with the commands here.
---

A Trioditis server can run under another server that manages it, such as a Trioditis home server, which shows it in its own pages and installs, updates and moves it. Its own accounts, keys and data stay its own. The manager drives it with the options and commands on this page. A standalone server needs none of them, and none changes anything until it's used.

## Installing behind another server's edge

```sh
deploy/install/install.sh --public-url https://chat.example.com \
  --edge-network apps-chat --trusted-proxies 192.168.1.5/32 \
  --proxy-address 192.168.1.5 --frame-ancestors https://home.example.com \
  --no-updater --no-setup-link
```

| Option                        | What it does                                                                                                                                                                                                                                                                                     |
| ----------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `--edge-network <name>`       | Caddy publishes no port, and joins `<name>`, a Docker network the other server made, as `messages-web`, where its edge sends this server's requests. Caddy trusts that network's subnets, read each time the server starts, and `--trusted-proxies` (required: the proxy in front of the edge).  |
| `--proxy-address <IPv4>`      | The backend reaches the public name at the proxy's address, whatever DNS says, to fetch the sign-in keys. Nothing else changes. Works with any `--public-url` install.                                                                                                                           |
| `--frame-ancestors <origins>` | Origins, besides this one, that may show the app in a frame (`https://` origins, comma-separated).                                                                                                                                                                                               |
| `--prepare-only`              | Writes `deploy/.env` (settings, secrets and both key pairs, made with OpenSSL by `deploy/scripts/gen-keys.sh`) and the runtime files, then stops, **without calling Docker at all**. The run that starts the server adds what needs Docker: the Convex admin key and the edge network's subnets. |
| `--if-changed`                | Does nothing (no build, no function deploy, no restart) when this commit, with these settings, is what's installed and every service that should run is running.                                                                                                                                 |
| `--images-from <tag>`         | Uses images built earlier under `<tag>` (`build-images.sh --tag <tag> --print-ids`), checked against `--image-ids <file>`, instead of building. A missing or different image refuses, with nothing tagged.                                                                                       |

The settings are kept for reruns, as every install option is; `''` drops one. `deploy/trioditis config --all-profiles` resolves every service the install could run, enabled or not (Telegram's included), for a manager's checks. It prints secrets, so it never writes a file.

In a frame, the app sends what a frame can't do to its own page, in a new tab: adding a passkey or setting one to unlock, and turning on notifications. A passkey sign-in or unlock that fails in the frame offers the tab too, beside the password. Both share the same sign-in and unlocked key.

## Holding the bridges

A bridge host that runs can take in messages from its network at once. While a server is being updated, restored or moved, that would mean messages its backup doesn't have, or two copies of a server connected to the same accounts. So the bridges can be **held**:

```sh
deploy/trioditis hold            # Hold: remove every bridge host's container
deploy/trioditis hold --check    # Exits non-zero unless held, with no bridge container in any state
deploy/trioditis start-bridges   # Lift the hold and start the enabled bridge hosts
```

`hold` takes each bridge container's restart policy away, records the hold in `deploy/.bridge-hold` (as `activating`), removes every bridge container, then records it `active`. A `hold` that's cut off is finished by the next command that takes the install's lock, or run again. While the hold is there, nothing in the bundle creates or starts a bridge host: the installer leaves them out (and removes any it finds), `deploy/trioditis up`, `start`, `restart`, `run`, `create`, `scale`, `unpause` and `watch` refuse to name one and leave them out otherwise, and a restore keeps the hold. Only `start-bridges` lifts it, once the gateway is up.

## Updating

```sh
deploy/trioditis update --to <commit> --backup-dir <dir> [--images-from <tag> --image-ids <file>]
deploy/trioditis start-bridges          # Once the manager has checked the new version
deploy/trioditis update --finish <commit>
```

`update --to` refuses a commit whose bundle doesn't have the bridge hold and the update marker (any from before them), and one whose Postgres has another major version. Otherwise it writes `deploy/.update` first, and from then on nothing starts the server but the update (start commands and a plain `install.sh` refuse), until it's finished, called off or undone. It holds the bridges, backs the server up with `--keep-stopped` into `<dir>`, and goes on only once the backup and `deploy/.last-backup` (which names it) are flushed to disk, and the backup opens with this install's `BACKUP_KEY` and is from the version installed. `deploy/trioditis backup-check <backup>` makes that last check by hand: it checks the backup's three files are there, decrypts its settings with this install's key, checks they agree with its `backup.info`, and prints its project and version, to compare with the version installed. It doesn't read the archive through; a restore does, before it changes anything. Then it checks the commit out and runs its installer with `--update-backup <that backup>`, which lets the database-image check count that backup as the installed version's even when `deploy/.env` already names the new one. It ends with the bridges still held.

- **A backup that fails, can't be flushed to disk, or isn't the one `.last-backup` names:** the version installed starts again, not upgraded, a hold the update made is lifted, and `deploy/.update` goes. The data is as it was; a backup that was published stays where it is, and `.last-backup` may name it.
- **An install that fails, or a crash:** `deploy/trioditis update --to <commit> --resume` carries on, with the same backup and never another; or `deploy/trioditis restore <the backup>` goes back, which also clears `deploy/.update`.
- **Called off before the backup:** `deploy/trioditis update --cancel`.

A hold that was there before the update (`held-before=yes` in `deploy/.update`) is the caller's, and the update never lifts it.

## Checking the sign-in keys' route

```sh
deploy/trioditis jwks-check
```

The backend checks every sign-in against keys it fetches from the public address. `jwks-check` makes that fetch from the backend, as the installer's last check does, but exits non-zero unless it gets a JSON key set (within 30 tries), and prints only the status. The installer only warns, so it's what proves the route once the proxy sends the public address to this server.

## The test fixture's network

For tests only, `install.sh --networks <list>,fixture` builds a stand-in network into the bridge host (never part of `all`, and never in a server's images). Any username signs in to it. It delivers each line of `deploy/runtime/fixture/queue` as a message from its contact, through the normal path (sealed, the bridge's journal, the gateway and Convex), and stops while `deploy/runtime/fixture/off` exists. The queue is outside every volume, so a backup or a restore neither loses a queued marker nor brings one back.
