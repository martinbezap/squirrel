---
title: Syncing & first use
description: Push configured volumes to their destinations with verification, and bootstrap first-use destinations safely with --init.
---

`squirrel sync` pushes configured volumes to their destinations.

```sh
squirrel sync pictures              # all destinations declared on pictures
squirrel sync pictures --to nas     # just one
squirrel sync                       # every (volume, destination) pair in config
```

- No argument → sync every `(volume, destination)` pair in config.
- One argument → every destination declared on that volume.
- `--to <dest>` → narrow to a single pair.

## Verification

Every push hashes each file with BLAKE3 as it sends it, and refuses a file that
no longer matches the index. What is checked afterwards depends on where it
landed:

| Destination | After the transfer | Can free space through offload |
|---|---|---|
| `local`, mirror or packed | read back through BLAKE3 | yes |
| `sftp`, packed, server with a hash command | the server's hash matches the bytes sent | yes |
| `sftp`, packed, server without one | size | no |
| `sftp`, mirror, server with a hash command | the server's hash matches the bytes sent | yes |
| `sftp`, mirror, server without one | size and mtime | only what `verify` has [read back](/squirrel/guides/verification/#a-mirror-on-sftp) |
| `kopia` | `kopia snapshot verify` | no |

See [offsite verification](/squirrel/guides/verification/) for the checks that
run long after the push, and [peer sync](/squirrel/guides/peer-sync/) for syncs
between machines, where both ends hash every byte.

Sync never deletes at a destination: files removed locally remain there. The
exception is a [kopia destination](/squirrel/layouts/kopia/), where kopia deletes
old snapshots by its own rules. A mirror or packed destination keeps
[no permissions, empty folders or links](/squirrel/start/hub-and-laptop/#what-a-copy-doesnt-keep).

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--to <dest>` | all | Limit to this destination name. |
| `--dry-run` | off | Preview what a push would transfer without transferring; no runs row is written. Refused on `kopia`. |
| `--init` | off | Authorise first-use destination bootstrap (see below). |
| `--progress`, `-P` | auto on a TTY | Show a live transfer progress line (files, bytes, rate, ETA). |

## First use and the `.squirrel-volume` marker

A `local` or `sftp` destination needs `--init` **once** for each volume, and a
kopia repository once; without it squirrel refuses to create anything:

```sh
squirrel sync pictures --to nas --init   # first time only
squirrel sync pictures --to nas          # every time after
```

`--init` authorises the one-time first-use setup, by destination type:

- **`local`, `sftp`** — write a `.squirrel-volume` marker under the
  destination's volume directory. On a `local` destination whose root does not
  exist yet, `--init` also creates the root. Every later sync **requires** that
  marker and refuses if it is missing (a missing marker after the fact almost
  always means the root is wrong — an unmounted disk, a typo, or the wrong
  server). A marker that names a *different* volume is always refused, with or
  without `--init`. A packed destination also refuses a marker that names another
  node (see [packed](/squirrel/layouts/packed/#one-machine-pushes-a-volume)). A mirror also refuses a volume's first push, `--init` or not,
  onto a volume directory that already holds files squirrel has no record of
  writing (see [mirror](/squirrel/layouts/mirror/#how-a-mirror-is-written)). The
  marker sits at the volume root in both layouts, and is filtered out of every
  transfer, comparison, and restore.
- **`kopia`** — permits `kopia repository create` when connecting finds no
  repository.

### Why a flag rather than auto-create

A missing marker (or a missing kopia repository) is ambiguous — it could mean
"genuinely new" or "the destination I expect is unreachable right now."
Auto-creating in the second case would mint a fresh **empty** target and record
what lands in it as a good copy; on a `local` disk or an `sftp` server,
[`offload`](/squirrel/guides/offloading/) could then trust it and delete the only
local copy.

Requiring `--init` keeps that irreversible "create a new target" step a one-time,
human-driven act. In particular, **the agent/scheduler never passes `--init`**,
so an unattended sync can never silently create an empty target on a transient
outage.
