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

When content at a path changes, the prior row is flipped to `superseded` and a
new row inserted; the old hash is never rewritten in place. This is the
[core principle](/squirrel/start/principle/) in action.

A folder's `path` may itself be a symlink. Symlinks inside it are skipped, and so
are files named `.squirrel-restore-<digits>`, the temporary files of an
interrupted [restore](/squirrel/guides/restore/). Folders whose name starts with
`.squirrel-probe-` are skipped too:
[offload](/squirrel/guides/offloading/#a-required-destination-is-looked-at) makes
them for a moment, while it asks a node or looks at a destination on sftp.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--shallow` | off | Skip re-hash when `(size, mtime)` match the stored row. |
| `--dry-run` | off | Report what would change without writing to the database. |
| `--workers N` | `NumCPU()` | Number of hashing workers (`0` = `runtime.NumCPU()`). |
| `--progress`, `-P` | auto on a TTY | Show a live, throttled progress line on stderr. |

`--shallow` trades integrity for speed: it trusts the filesystem's `(size,
mtime)` rather than re-reading and re-hashing file bytes. Use it for quick
re-scans of large trees; use a full index (or [`squirrel audit --deep`](/squirrel/guides/auditing/))
when you want to catch silent bit-rot.

A file that got a new modification time and kept its content counts as
unchanged. The index records the new time, since
[`offload`](/squirrel/guides/offloading/) frees a file only while its time on disk
matches the indexed one.

## Beside a sync from another machine

An index or audit run and a sync which the agent receives write the same folder,
so one waits for the other:

- While a sync is being received, `squirrel index` and `squirrel audit` are
  refused and record no run. Wait until the sync has ended, or end it with the
  [`squirrel runs fail <id>`](/squirrel/reference/cli/#squirrel-runs-fail) which
  the message names. The agent's own index and audit skip the volume and try
  again later.
- While an index or audit run works, a new sync is refused. The sender tries
  again with its next one.

`--dry-run` writes nothing and runs beside a sync. A process which is killed lets
go of the folder, but its run stays `running`, so the next index is refused with
`index already running` until `squirrel runs fail <id>` or a start of the agent
has ended that run. One which hangs keeps it until it is ended. The lock is an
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
- A volume [hook](/squirrel/guides/hooks/) fires after every successful index
  run.
