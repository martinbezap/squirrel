---
title: Set up a hub and a laptop
description: A hub that receives a laptop's photos, gives it those of your other machines, copies them to a second place, and lets the laptop free space.
---

The `hub` is always on. The `laptop` starts every sync, so it needs no open port.
Each sync first brings the hub's new files, edits and deletions to the laptop, then sends
the laptop's. The hub keeps every deleted file in its history.
[More on both halves](/squirrel/guides/peer-sync/#new-files-and-edits-come-here-first).

## Before you start

- An address the laptop reaches the hub at, here `https://hub.home:8443`.
- A free port on the hub, here `8443`, open for the laptop.
- Room on the hub for the photos and the old versions it keeps, and on the laptop
  for all photos the hub has. A replaced or deleted photo takes its room on the laptop
  [for a while longer](/squirrel/guides/peer-sync/#where-the-replaced-version-goes).
- A second place for the hub to copy to, such as another disk.
- [Squirrel](/squirrel/start/install/) on both, with the same `squirrel version`.
- The command blocks are for bash: run `bash` first and paste them there.

## 1. The hub's config

```sh
mkdir -p ~/.squirrel ~/photos
openssl rand -base64 32    # a random token, for the config below
```

Save this as `~/.squirrel/config.toml`, with your token. The second place can also
be an [SFTP server](/squirrel/configuration/destinations/#sftp), and can be
[encrypted](/squirrel/start/quickstart/#set-up-an-encrypted-destination).

```toml
db        = "~/.squirrel/index.db"
node_name = "hub"
[agent]
listen = "0.0.0.0:8443"
[agent.tls]
cert = "~/.squirrel/agent.crt"
key  = "~/.squirrel/agent.key"
[agent.auth]
token = "paste-the-random-token-here"
[volumes.photos]
path    = "~/photos"
mode    = "mutable"   # edits and deletions travel
sync_to = ["backup"]
[destinations.backup]
type = "local"
root = "/mnt/backup/squirrel"
format = "mirror"
# nothing else checks it: no folder here has it in offload_requires
verify_every = "168h"
```

Run `chmod 600 ~/.squirrel/config.toml`, as it holds tokens, then
`squirrel agent cert`. Step 3 passes its `sha256:` line to the laptop.

`mode` says what a sync may do with a file that exists, and the hub refuses a folder
without it. With `"archive"` instead, a file stays until `squirrel delete`
([archive and mutable folders](/squirrel/guides/peer-sync/#archive-and-mutable-folders)).

## 2. The laptop's config

On the laptop, run `mkdir -p ~/.squirrel`, save this as `~/.squirrel/config.toml`,
and run `chmod 600 ~/.squirrel/config.toml`:

```toml
db        = "~/.squirrel/index.db"
node_name = "laptop"
[agent]
[volumes.photos]
path    = "~/photos"
sync_to = ["hub"]
```

Give each machine a folder of its own, neither one inside the other. `offload`
frees nothing where the hub looks at the laptop's own folder, over a network share
or through a link, [with exceptions](/squirrel/guides/offloading/#a-required-node-is-asked).

## 3. Pair them, on the hub

```sh
squirrel node pair laptop --local-endpoint https://hub.home:8443
```

Copy only these parts of the two halves it prints, as only the laptop starts syncs.
To the end of the hub's config:

```toml
[agent.auth.peers.laptop]
bearer = "…"
```

And to the end of the laptop's config:

```toml
[nodes.hub]
endpoint = "https://hub.home:8443"
[nodes.hub.auth]
bearer = "…"
[nodes.hub.tls]
cert_fingerprint = "sha256:…"
```

Run `squirrel config check` on both. Both say `resolvable`. An empty `photos` on
the hub gets a warning, which is right for now.

## 4. The first sync

If `~/photos` on the hub already holds files, run `squirrel index photos` there
first, and the laptop gets them too. Where a file differs, the hub's keeps the name,
and the laptop's gets
[one of its own](/squirrel/guides/peer-sync/#the-same-file-edited-on-two-machines) beside it.

On the hub, run `squirrel agent` in a terminal that stays open. It says
`agent listening`. Then on the laptop:

```sh
squirrel index photos        # added= counts your files
squirrel sync photos         # status=success
```

On the hub, in a second terminal. The first `sync` needs `index` before it, and
`--init` this one time:

```sh
squirrel index photos
squirrel sync photos --init  # status=success
squirrel verify              # changed=0 missing=0
squirrel status              # overall: green, and so on the laptop
```

## 5. Let it run

On both machines, add `sync_every = "1h"` under `[volumes.photos]`, and press
Ctrl-C in the hub's terminal. Then let the system start the agent, on both.

```sh
# Linux
mkdir -p ~/.config/systemd/user
cat > ~/.config/systemd/user/squirrel.service <<EOF
[Service]
ExecStart=$(command -v squirrel) agent
Restart=on-failure
[Install]
WantedBy=default.target
EOF
systemctl --user enable --now squirrel
sudo loginctl enable-linger "$USER"  # runs while you are logged out
systemctl --user status squirrel     # active (running)
```

```sh
# macOS
mkdir -p ~/Library/LaunchAgents
cat > ~/Library/LaunchAgents/squirrel.agent.plist <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>Label</key><string>squirrel.agent</string>
  <key>ProgramArguments</key>
  <array><string>$(command -v squirrel)</string><string>agent</string></array>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>$HOME/.squirrel/agent.log</string>
</dict></plist>
EOF
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/squirrel.agent.plist
tail ~/.squirrel/agent.log  # "listening" or "scheduler running"
```

Restart the agent after an upgrade, and stop it for `restore --whole-computer` and `db restore`:

- Linux: `systemctl --user restart squirrel`, or `stop` instead of `restart`.
- macOS: `launchctl kickstart -k gui/$(id -u)/squirrel.agent` restarts it, and
  `launchctl bootout gui/$(id -u)/squirrel.agent` stops it until you run
  `launchctl bootstrap` again, as above.

The agent doesn't see your shell's variables: write an `{ env = "…" }` secret into
the config, or on Linux add `Environment=` under `[Service]`. On macOS, give
`squirrel` Full Disk Access (System Settings, Privacy & Security), or it may not
read Documents, a Photos library, external disks or network volumes. After a
restart, a Mac as the hub starts its agent only once somebody logs in.

For another machine, repeat steps 2 to 5 on it with a name of its own in place of
`laptop`. After a few hours each has the new files and edits of the other.

## 6. Free space

On the laptop, add `offload_requires = ["hub"]` under `[volumes.photos]`. Start
with a small folder, here `2016/`, that you have also copied elsewhere by hand.
Once the laptop has synced and the hub has synced after that, run
`squirrel status` on the hub. Expect `overall: green` and, in the `backup` row
(the hub's second copy), `STATE` `same` and `0` under `MISSING`. Then, on the
laptop:

```sh
squirrel offload photos 2016/ --dry-run  # expect not_durable=0
squirrel offload photos 2016/            # the files leave the laptop
squirrel restore photos 2016/ --from hub # the way back
squirrel index photos
```

If the hub loses an offloaded file, the laptop's weekly check turns `status` red:
[what to do then](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file).

## What a copy doesn't keep

- Permissions: a private file on the laptop is readable for others on the hub. A
  restored file, or one that a sync brought from the hub, is readable only by you,
  and such a script isn't executable. An edit that a sync brings keeps the permissions
  of the file it replaces.
- Empty folders and symbolic links.

## When a machine dies

- The laptop: [Rebuilding a machine from its hub](/squirrel/guides/disasters/#rebuilding-a-machine-from-its-hub).
- The hub: [When the hub dies](/squirrel/guides/disasters/#when-the-hub-dies-squirrel-restore---whole-computer).
