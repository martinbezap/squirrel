---
title: Indexing
description: Walk a configured volume, hash regular files by BLAKE3, and update the index incrementally. Rows are never deleted — missing files are flagged.
---

`squirrel index` walks a config-declared volume, hashes regular files, and
updates the index.

```sh
squirrel index pictures
```

Indexing takes exactly one positional argument — a **volume name** declared in
config. Indexing by raw path is not supported.

## Incremental by default

Re-running `squirrel index` updates the index incrementally:

- new files are **added**,
- modified files are **re-hashed**,
- files no longer on disk are flagged as **missing** — rows are **not** deleted.
  While a [restore of the folder is unfinished](/squirrel/guides/restore/#a-restore-that-didnt-finish),
  none is.

When content at a path changes, the prior row is flipped to `superseded` and a
new row inserted; the old hash is never rewritten in place. This is the
[core principle](/squirrel/start/principle/) in action.

A folder's `path` may itself be a symlink. Symlinks inside it are skipped, and so
are files named `.squirrel-restore-<digits>`, the temporary files of an
interrupted [restore](/squirrel/guides/restore/). Folders whose name starts with
`.squirrel-probe-` are skipped too:
[offload](/squirrel/guides/offloading/#a-required-destination-is-looked-at) makes
them for a moment, while it asks a node or looks at a destination on sftp. So is
every file with one of the
[ignored names](/squirrel/reference/configuration/#ignored-names), on a Mac by
default `.DS_Store`.

## What can't be read

A file or folder without read permission is skipped, and the run ends `partial` with
the names in its error. A [sync](/squirrel/guides/syncing/) still copies the rest.
[`squirrel status`](/squirrel/reference/cli/#squirrel-status) reads amber and names
them until an index run has skipped nothing, and no vanished file of the folder is
recorded as missing meanwhile. The agent's log names them in an `index.unread` line.

The agent's frequent index run doesn't open a file whose size and time are as it knows
them. So it doesn't notice that such a file can't be read any more, and `status` is
green again after it. `squirrel index` and a run of `full_index_every` open every file.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--shallow` | off | Skip re-hash when `(size, mtime)` match the stored row. |
| `--dry-run` | off | Report what would change without writing to the database. |
| `--workers N` | `NumCPU()` | Number of hashing workers (`0` = `runtime.NumCPU()`). |
| `--progress`, `-P` | auto on a TTY | Show a live, throttled progress line on stderr. |

`--shallow` trades integrity for speed: it trusts the filesystem's `(size,
mtime)` rather than re-reading and re-hashing file bytes. Use it for quick
re-scans of large trees, and a full index when you want to catch silent bit-rot.

A file that got a new modification time and kept its content counts as
unchanged. The index records the new time, since
[`offload`](/squirrel/guides/offloading/) frees a file only while its time on disk
matches the indexed one.

## Reading every file on a schedule

The [agent](/squirrel/guides/agent/) indexes by size and time. A file that a disk
damaged keeps both, so only reading it shows the damage:

```toml
[agent]
full_index_every = "720h"
```

The agent then indexes every folder reading every file, once the last index of the
folder that did so is that old, whether the agent or you ran it. A folder that was
never read in full is due at once. Folders take turns, one at a time, beside the
syncs of the others, and a folder that is syncing gets its turn after the sync.
Its next sync starts when the full index has finished. A full index that failed
is tried again after 24 hours, or after the cadence where that is shorter. Without
the setting the agent never reads every file again. The agent's log line for each
index counts the files added, modified and missing.

`index` can't tell damage from an edit. A file with different content counts as a
new version, and the old one stays at the destinations. When a machine that
receives syncs finds changed or missing files this way, the next sync to it says
so. That machine itself
[warns about files that vanished](/squirrel/guides/peer-sync/#a-file-that-vanishes-from-the-hub). [`squirrel verify`](/squirrel/guides/verification/) checks the copies; a full
index checks the files you work on.

## Beside a sync from another machine

An index run and a sync which the agent receives write the same folder,
so one waits for the other:

- While a sync is being received, `squirrel index` is
  refused and records no run. Wait until the sync has ended, or end it with the
  [`squirrel runs fail <id>`](/squirrel/reference/cli/#squirrel-runs-fail) which
  the message names. The agent's own index skips the volume and tries
  again later.
- While an index run works, a new sync is refused. The sender tries
  again with its next one.

`--dry-run` writes nothing and runs beside a sync. A process which is killed lets
go of the folder, and the next index run or sync
[ends its run](/squirrel/concepts/runs/#runs-of-a-killed-process) and starts.
One which hangs keeps the folder until it is ended. The lock is an
empty `….folder-….lock` file next to the index database, one per volume.

## Progress output

`--progress` is auto-enabled when stdout is a TTY and off for pipes, cron, and
the agent. It shows files, bytes, and rate. `--progress=false` forces it off. The
final summary line is unchanged either way.

## What indexing feeds

The index is the source of truth for every other command:

- [`squirrel query`](/squirrel/reference/cli/#squirrel-query) reads it
  to look up content.
- [`squirrel sync`](/squirrel/guides/syncing/) pushes indexed content to
  destinations.
- [`squirrel offload`](/squirrel/guides/offloading/) checks durability against it
  before deleting local bytes.
