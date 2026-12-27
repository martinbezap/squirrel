---
title: On-disk layouts
description: What a mirrored and a packed destination look like, plus the reserved .squirrel-* directories.
---

This page shows the on-disk shape of each destination layout. For the behavior
behind each, see [Mirror](/squirrel/layouts/mirror/) and
[Packed](/squirrel/layouts/packed/).

## Mirror (default)

A tree shaped like the local volumes:

```
<dest.root>/
  pictures/
    .squirrel-volume                         # names the volume
    2024/cat.jpg
    .squirrel-history/run-7/2024/cat.jpg     # prior content of cat.jpg
    .squirrel-index/run-12                   # receipt for run 12
    .squirrel-index/index-20260604T120000.000Z-run-12.db   # global index snapshot (ride-along)
  docs/
    invoice.pdf
    .squirrel-history/run-9/invoice.pdf
```

## Packed

Shared `objects/` and `packs/` directories at the root, and one `index/` per
volume:

```
<dest.root>/
  objects/
    26e7…e5ad                                # large files (>= pack_threshold)
  packs/
    9f3a…1c02                                # one immutable tar.zst pack of small files
    map-13                                   # placement map for run 13
  pictures/
    .squirrel-volume
    index/run-12                             # immutable manifest segment for run 12
    index/run-13
    .squirrel-index/index-…-run-13.db
```

## Encrypted packed

An [encrypted](/squirrel/layouts/encrypted/) destination has the same shape.
Every file is an age file, and the names of objects, packs and volume
directories are [keyed hashes](/squirrel/reference/formats/#encrypted-destinations):

```
<dest.root>/
  .squirrel-naming                           # root marker
  objects/
    b5e9…a0fd
  packs/
    c44d…e4a7
    map-13
  8b1e…01c4/                                 # the volume "pictures"
    .squirrel-volume
    index/run-12
    .squirrel-index/index-…-run-13.db
```

## Reserved directories

Five directory names are reserved and **filtered out** of all sync and restore
transfers (and from peer-sync), so squirrel's own bookkeeping is never mistaken
for user content. [`offload`](/squirrel/guides/offloading/) never frees a file
under any of them, since no push sends it:

| Directory | Purpose |
|---|---|
| `.squirrel-history/run-<id>/` | Prior bytes of the files a sync run replaced on a [mirror](/squirrel/layouts/mirror/), or moved on a machine receiving a [peer sync](/squirrel/guides/peer-sync/). Where a receiving machine's `run-<id>/` already holds that path, as after its index was made anew, the file goes to `run-<id>-2/`, then `run-<id>-3/`. |
| `.squirrel-conflicts/run-<id>/` | The version a [peer sync](/squirrel/guides/peer-sync/#conflicts-and-the-contested-freeze) conflict preserved on the receiving machine. A path already taken there gets `~2`, `~3` and so on. Where a file there stands where one of its folders is needed, it goes to `run-<id>-2/<path>~2`, or a later number. |
| `.squirrel-index/` | Ride-along [index snapshots](/squirrel/configuration/index-snapshots/), and a mirror's receipts. |
| `.squirrel-restore-history/run-<id>/` | Files displaced by a [restore](/squirrel/guides/restore/#restoring-in-place) into the volume's folder. Where `run-<id>/` already holds that path, the file goes to `run-<id>-2/`, then `run-<id>-3/`. |
| `.squirrel-staging/` | In-flight writes, renamed onto their names once confirmed: `run-<id>/` on a destination, `incoming-<id>/` on a machine receiving a [peer sync](/squirrel/guides/peer-sync/). |

A receiving machine removes its `incoming-<id>/` folder when the sync ends, or
at the next agent start if the agent was killed, so a half-received file never
takes a name in the volume. The agent removes, and `squirrel index` skips, only
a folder named for a received sync that the machine's own index records.
Anything else under `.squirrel-staging/` is left alone. Where a subfolder of the
volume is on another disk than its root, the temporary file lies beside its
destination as `.squirrel-incoming-*` or `.squirrel-copy-*`. A kill then leaves
it there, and it is indexed like any other file.

A [restore](/squirrel/guides/restore/) writes each file as
`.squirrel-restore-<digits>` beside its path before it renames it into place.
`squirrel index` skips that name, and the next restore into the folder removes
what an interrupted one left.

At the root of a volume tree, the `.squirrel-volume` marker is staged as
`.squirrel-volume.tmp` before it is renamed into place. A killed write can leave
that file behind: it is not indexed, and the next write of the marker replaces
it.

A directory literally called `.squirrel-history` or `.squirrel-staging` in your
**source** volume is also filtered (with a warning) to keep the reserved name out
of the destination tree by accident.

## Related formats

The JSONL formats inside `index/run-<id>` and `packs/map-<run>` are documented in
[Manifest & pack formats](/squirrel/reference/formats/).
