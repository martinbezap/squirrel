---
title: Index snapshots
description: After every successful sync, squirrel snapshots the whole index to a local tier and rides a copy along to the destination.
---

The catalog should be as redundant as the data it describes. After every
successful sync, squirrel takes one `VACUUM INTO` snapshot of the whole index (a
self-contained, `db check`-able `.db` file) to a **local tier** and — for syncs
to a `local` or `sftp` destination — rides a copy **along to the destination**,
under each synced volume's `.squirrel-index/`.

The destination then holds the data *and* the index that explains it.

## Where and how many

It always happens, with nothing to set up. The `[backups]` table says where and
how many copies are kept:

```toml
[backups]
dir        = ""     # local snapshot directory (default: <dir of db>/backups)
keep       = 7      # local snapshots kept (rotation; 0 = keep all)
cloud_keep = 7      # snapshots kept per <dest>/<volume>/.squirrel-index/ (0 = keep all)
```

## Naming and behavior

Snapshots are named `index-<ISO8601>-run-<id>.db` — lexically sortable and
traceable to the run that produced them. A snapshot is taken after each volume
and destination pair syncs, so the copy that rides along records that sync.
Locally, each `squirrel sync` keeps only its last, most complete snapshot, so
`keep` counts syncs; the agent syncs one pair at a time, so there it counts
pairs. A snapshot or upload failure is surfaced as a warning but **never fails
the sync**.

The `.squirrel-index/` directory is filtered out of all sync and restore
transfers and from peer-sync, so a snapshot is never mistaken for user content.

:::caution[Privacy]
The ride-along payload is the *full global* `index.db` — paths and BLAKE3 hashes
for **all** volumes (never file contents), so every destination a volume syncs
to holds the catalog of every other volume too. On an
[encrypted](/squirrel/layouts/encrypted/) destination it is encrypted like every
other file. On any other `local` or `sftp` destination it is stored in clear, so
use encrypted destinations where nobody else may read your paths.
:::

A snapshot on an encrypted destination is encrypted to your newest key. After
`squirrel key new`, store the new recovery kit at once: an older kit opens none
of the snapshots taken since, and after `cloud_keep` more pushes none that are
left.

## Manual snapshots

You can take, check, and restore index snapshots on demand with the
[`squirrel db`](/squirrel/reference/cli/#squirrel-db) subcommands:

```sh
squirrel db backup --to /path/snapshot.db --keep 7
squirrel db check
squirrel db restore /path/snapshot.db
```
