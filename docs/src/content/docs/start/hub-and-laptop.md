---
title: Set up a hub and a laptop
description: A hub that receives a laptop's photos, copies them to a second place, and lets the laptop free space.
---

The `hub` is always on and receives. The `laptop` only sends, so it needs no open
port. Both have a folder `photos`.

## Before you start

- An address the laptop reaches the hub at, here `https://hub.home:8443`.
- A free port on the hub, here `8443`, open for the laptop.
- Room on the hub for the folder and the old versions it keeps.
- A second place for the hub to copy to, such as another disk.
- [Squirrel](/squirrel/start/install/) on both, with the same `squirrel version`.

## 1. The hub's config

On the hub:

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
sync_to = ["backup"]

[destinations.backup]
type         = "local"
root         = "/mnt/backup/squirrel"   # a full path: ~ does not work here
verify_every = "168h"
```

```sh
chmod 600 ~/.squirrel/config.toml    # it holds tokens
squirrel agent cert                  # prints a sha256: line
```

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

## 3. Pair them

On the hub:

```sh
squirrel node pair laptop --local-endpoint https://hub.home:8443
```

It prints two halves. The laptop only sends, so copy just these parts. From the
half for the hub, add this to the end of the hub's config:

```toml
[agent.auth.peers.laptop]
bearer = "…"
```

From the half for the laptop, add this to the end of the laptop's config:

```toml
[nodes.hub]
endpoint = "https://hub.home:8443"
[nodes.hub.auth]
bearer = "…"
[nodes.hub.tls]
cert_fingerprint = "sha256:…"
```

Then run `squirrel config check` on both. The last line ends with `resolvable`. On
the hub it warns that `photos` is empty, which is right for now.

## 4. The first sync

If `~/photos` on the hub already holds files, run `squirrel index photos` there
first. A file that differs from the laptop's is then kept as a
[conflict](/squirrel/guides/peer-sync/#conflicts-and-the-contested-freeze).

On the hub, in a terminal that stays open:

```sh
squirrel agent               # says "agent listening"
```

On the laptop:

```sh
squirrel index photos        # added= counts your files
squirrel sync photos         # status=success
```

On the hub, in a second terminal. `index` has to come before the first `sync`,
and `--init` is needed once:

```sh
squirrel index photos
squirrel sync photos --init  # status=success
squirrel verify              # changed=0 missing=0
squirrel status              # overall: green
```

And `squirrel status` on the laptop says `overall: green` too.

## 5. Let it run

On both machines, add `sync_every = "1h"` under `[volumes.photos]`. Press Ctrl-C
in the hub's terminal. Then have the system start the agent, on both machines.

Linux:

```sh
mkdir -p ~/.config/systemd/user
cat > ~/.config/systemd/user/squirrel.service <<EOF
[Service]
ExecStart=$(command -v squirrel) agent
Restart=on-failure
[Install]
WantedBy=default.target
EOF
systemctl --user enable --now squirrel
sudo loginctl enable-linger "$USER"    # also runs while you are logged out
systemctl --user status squirrel       # active (running)
```

macOS:

```sh
mkdir -p ~/Library/LaunchAgents
cat > ~/Library/LaunchAgents/squirrel.agent.plist <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>Label</key><string>squirrel.agent</string>
  <key>ProgramArguments</key>
  <array><string>$(command -v squirrel)</string><string>agent</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>$HOME/.squirrel/agent.log</string>
</dict></plist>
EOF
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/squirrel.agent.plist
tail ~/.squirrel/agent.log
```

An agent started this way lacks two things. It has none of your shell's
variables, so write `{ env = "…" }` secrets into the config as text. On macOS it
may not read folders such as Documents, Desktop or a Photos library until you
give `squirrel` Full Disk Access in System Settings, under Privacy & Security.

## 6. Free space

On the laptop, add `offload_requires = ["hub"]` under `[volumes.photos]`. Start
with a small folder, here `2016/`, that you have also copied elsewhere by hand.

First run `squirrel status photos` on the laptop. The `backup` row, the hub's
second copy, has to read `same` with `0` under `MISSING`. It updates when the
laptop syncs. Then:

```sh
squirrel offload photos 2016/ --dry-run   # "would offload", and not_durable=0
squirrel offload photos 2016/             # the files leave the laptop
squirrel restore photos --from hub --in-place   # the way back
squirrel index photos
```

If the hub loses an offloaded file, the laptop's weekly check of the hub turns
`squirrel status` red:
[what to do then](/squirrel/guides/verification/#a-machine-lost-a-freed-file).

## What a copy doesn't keep

- Permissions: a file only you can read on the laptop is readable for others on
  the hub, and a restored script isn't executable.
- Empty folders and symbolic links.
- A folder syncs in one direction only, from the laptop to the hub.
