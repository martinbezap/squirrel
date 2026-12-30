---
title: Syncing & first use
description: Push configured volumes to their destinations with verification, and bootstrap first-use destinations safely with --init.
---

`squirrel sync` pushes configured volumes to their destinations. A sync to another
machine first [brings that machine's new files and edits here](/squirrel/guides/peer-sync/#new-files-and-edits-come-here-first).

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
| `local`, mirror or encrypted | read back through BLAKE3 | yes |
| `sftp`, encrypted, server with a hash command | the server's hash matches the bytes sent | yes |
| `sftp`, encrypted, server without one | size | no |
| `sftp`, mirror, server with a hash command | the server's hash matches the bytes sent | yes |
| `sftp`, mirror, server without one | size and mtime | only what `verify` has [read back](/squirrel/guides/verification/#a-mirror-on-sftp) |

See [offsite verification](/squirrel/guides/verification/) for the checks that
run long after the push, and [peer sync](/squirrel/guides/peer-sync/) for syncs
between machines, where both ends hash every byte.

A sync to a destination never deletes: files removed locally remain there. A sync to a
machine [deletes there what you deleted here](/squirrel/guides/peer-sync/#deleted-files),
and that machine keeps each file in its history. A mirror
or encrypted destination keeps
[no permissions, empty folders or links](/squirrel/start/hub-and-laptop/#what-a-copy-doesnt-keep).

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--to <dest>` | all | Limit to this destination name. |
| `--dry-run` | off | Preview what a push would transfer, and what a sync to a machine would fetch, without transferring. No runs row is written, except by a sync to a machine. |
| `--confirm-deletions` | off | Delete the files that [wait for you](/squirrel/guides/peer-sync/#many-deletions-wait-for-you) on the other machines. Needs the volume. |
| `--init` | off | Authorise first-use destination bootstrap (see below). |
| `--progress`, `-P` | auto on a TTY | Show a live transfer progress line (files, bytes, rate, ETA). |

## First use and the `.squirrel-volume` marker

A `local` or `sftp` destination needs `--init` **once** for each volume; without
it squirrel refuses to create anything:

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
  without `--init`. An encrypted destination also refuses a marker that names another
  node (see [one machine per volume](/squirrel/layouts/packed/#one-machine-pushes-a-volume)). A mirror also refuses a volume's first push, `--init` or not,
  onto a volume directory that already holds files squirrel has no record of
  writing (see [mirror](/squirrel/layouts/mirror/#how-a-mirror-is-written)). The
  marker sits at the volume root in both formats, and is filtered out of every
  transfer, comparison, and restore.

### Why a flag rather than auto-create

A missing marker is ambiguous — it could mean
"genuinely new" or "the destination I expect is unreachable right now."
Auto-creating in the second case would mint a fresh **empty** target and record
what lands in it as a good copy; on a `local` disk or an `sftp` server,
[`offload`](/squirrel/guides/offloading/) could then trust it and delete the only
local copy.

Requiring `--init` keeps that irreversible "create a new target" step a one-time,
human-driven act. In particular, **the agent/scheduler never passes `--init`**,
so an unattended sync can never silently create an empty target on a transient
outage.
