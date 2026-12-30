---
title: Quickstart
description: Index a configured volume, sync it to its destinations, look up content by hash or path, and open the TUI.
---

This walkthrough assumes you have a config file declaring at least one volume and
destination — see [Config file & volumes](/squirrel/configuration/config-file/)
for the minimal setup. For two machines, follow
[Set up a hub and a laptop](/squirrel/start/hub-and-laptop/).

## Check the config first

```sh
squirrel config check
```

The first thing to run after writing a config. It reads the *config file* rather
than the database, so a volume you have declared but never indexed still shows
up, and it tells you affirmatively what it found:

```
1 volumes, 1 destinations, 0 nodes — all resolvable
```

That matters because `squirrel volumes` reads the database — before your first
index it prints an empty list and exits `0`, which looks identical to "nothing
configured".

## Index a volume

```sh
squirrel index pictures
```

Re-running `squirrel index` updates the index **incrementally** — new files are
added, modified files re-hashed, and files no longer on disk are flagged as
missing (rows are not deleted).

- `--shallow` skips re-hashing files whose `(size, mtime)` already match the
  stored row.
- `--dry-run` shows what would change without writing to the database.

See [Indexing](/squirrel/guides/indexing/) for details.

## Set up an encrypted destination

A [packed](/squirrel/layouts/packed/) destination on a disk or an SFTP server
can be [encrypted](/squirrel/layouts/encrypted/): squirrel encrypts every file
before it arrives, and the destination holds no key. Set it up once:

1. **Make the key.**

   ```sh
   squirrel key new
   ```

   It shows the **recovery kit**. Save it as a new entry in your password
   manager and paste it back from there. Only then does squirrel write the key
   file, `key.txt`, beside your config file. Lose both the kit and `key.txt` and
   nothing encrypted can ever be opened.

2. **Check the stored kit.** Open the entry in your password manager afresh and
   paste it:

   ```sh
   squirrel key check
   ```

3. **Declare the destination** in place of the `offsite` of the minimal config,
   and list `"offsite"` in the volume's `sync_to`:

   ```toml
   [destinations.offsite]
   type      = "sftp"
   host      = "offsite.example"
   user      = "backup"
   key_file  = "~/.ssh/offsite"   # the SSH login, unrelated to key.txt
   root      = "/data/squirrel"
   layout    = "packed"
   encrypted = true
   ```

   squirrel accepts an sftp server only when its
   [host key](/squirrel/configuration/destinations/#host-keys) is in
   `known_hosts`.

4. **Push**, the first time with `--init`:

   ```sh
   squirrel sync pictures --to offsite --init
   ```

5. **Verify** what arrived:

   ```sh
   squirrel verify offsite
   ```

   The server hashes each file with `sha256sum` and squirrel compares. On a
   server that
   [runs no hash command](/squirrel/guides/verification/#servers-without-a-hash-command),
   verify can only see that the files are there.

### What to keep in your password manager

The kit opens the files. A new machine also has to reach them, so keep all of
these:

- the recovery kit;
- the config file;
- the server login: the password, or the SSH key that `key_file` names;
- the server's host key line from `known_hosts`;
- the value of every `{ env = "…" }` secret. One unset variable fails the config
  load.

[`squirrel status`](/squirrel/reference/cli/#squirrel-status) and the TUI ask
for a [`squirrel key check`](/squirrel/reference/cli/#squirrel-key-check) every
30 days. It is a reminder: pushes and restores carry on. Running
[`squirrel key new`](/squirrel/reference/cli/#squirrel-key-new) again adds a new
key for new files. Store the new kit at once, as a new entry, and keep the old
ones.

### On a new machine

Put the config file, the login and the host key line back, set the `env`
secrets, and save the kit as `key.txt` beside the config, readable only by you
(`chmod 600`). Then:

```sh
squirrel restore --whole-computer --from offsite             # shows what is there, changes nothing
squirrel restore --whole-computer --from offsite --execute   # brings back the index and the files
```

This brings back the volumes that sync to `offsite`, and lists every other volume
with the command that brings it back. Run those commands before anything else.
The run ends with the commands that
[renew the proof](/squirrel/guides/disasters/#renew-the-proof-before-you-offload)
about each destination. Until you run them, `squirrel offload` frees nothing. See
[Disaster runbooks](/squirrel/guides/disasters/).

## Sync a volume to its destinations

```sh
squirrel sync pictures              # all destinations declared on pictures
squirrel sync pictures --to nas     # just one
squirrel sync                       # every (volume, destination) pair in config
```

Each volume needs a `squirrel index` before its first sync.

squirrel hashes every file as it sends it and refuses one that no longer matches
the index. What it can check afterwards
[depends on the destination](/squirrel/guides/syncing/#verification).

:::caution[First use needs `--init`]
A `local` or `sftp` destination needs `--init` once for each volume, which
writes the volume's marker, and a kopia repository needs it once, to be created.
Without it squirrel refuses to create anything — this keeps "create a new empty target" a human-driven act.
See [Syncing & first use](/squirrel/guides/syncing/).
:::

## Ask whether you are safe

```sh
squirrel status                 # every volume
squirrel status pictures        # just one
```

Per volume, one row per configured target: last sync, state, durability, verify
method, and evidence age — plus whether anything is offload-ready. The exit code
is the worst level found (`0` green, `1` amber, `2` red), so the same command
works as a scripted health check.

## Look up content

By BLAKE3 hex hash:

```sh
squirrel query 26e70f0a438787ee143979a9b519a4a330ea21e0a23d31fcb47051e70b8fe5ad
```

By path:

```sh
squirrel query ~/Pictures/foo.jpg
```

List duplicates, missing paths, or the full content history at a path:

```sh
squirrel query --duplicates
squirrel query --missing
squirrel query --history ~/Pictures/foo.jpg
```

## List recent runs

```sh
squirrel runs
squirrel runs --volume pictures --limit 5
squirrel runs --failed              # only failed, refused, aborted, or partial
squirrel runs --changes             # hide clean no-ops
```

Once the agent is running its cadences, most rows are no-ops. `--changes` and
`--failed` are how you keep the audit trail readable.

## Open the terminal UI

The trust surface: standing alarms, contested paths, live runs, and the
per-target coverage grid — plus an ncdu-style index browser.

```sh
squirrel tui
squirrel        # bare invocation opens the TUI when stdin/stdout are a terminal
```

## What's next

- [Destinations & secrets](/squirrel/configuration/destinations/) — configure
  local disks, SFTP servers and kopia repositories.
- [Destination layouts](/squirrel/layouts/mirror/) — mirror and packed.
- [Encryption](/squirrel/layouts/encrypted/) — what is encrypted, and what a
  destination can still see.
- [Offloading](/squirrel/guides/offloading/) — reclaim local space once content
  is durable elsewhere.
