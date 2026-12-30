---
title: On-disk layouts
description: What a mirrored and an encrypted destination look like, plus the reserved .squirrel-* directories.
---

This page shows the on-disk shape of each destination format. For the behavior
behind each, see [Mirror](/squirrel/layouts/mirror/) and
[Packs and objects](/squirrel/layouts/packed/).

## Mirror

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

## Encrypted

Shared `objects/` and `packs/` directories at the root, and one directory per
volume. Every file is an age file, and the names of objects, packs and volume
directories are [keyed hashes](/squirrel/reference/formats/#encrypted-destinations):

```
<dest.root>/
  .squirrel-naming                           # root marker
  objects/
    b5e9…a0fd                                # large files (4 MiB and up)
  packs/
    c44d…e4a7                                # one immutable pack of small files
    map-13                                   # placement map for run 13
  8b1e…01c4/                                 # the volume "pictures"
    .squirrel-volume
    index/run-12                             # immutable manifest segment for run 12
    index/run-13
    .squirrel-index/index-…-run-13.db
```

## Reserved directories

Five directory names are reserved and **filtered out** of all sync and restore
transfers (and from peer-sync), so squirrel's own bookkeeping is never mistaken
for user content. [`offload`](/squirrel/guides/offloading/) never frees a file
under any of them, since no push sends it:

| Directory | Purpose |
|---|---|
| `.squirrel-history/run-<id>/` | Prior bytes of the files a sync run replaced on a [mirror](/squirrel/layouts/mirror/), or replaced, moved or [deleted](/squirrel/guides/peer-sync/#deleted-files) on a machine receiving a peer sync. A machine that starts the syncs keeps [a replaced version](/squirrel/guides/peer-sync/#where-the-replaced-version-goes) there only if the other machine lacks it, and a deleted one after a sync was cut. Where a receiving machine's `run-<id>/` already holds that path, as after its index was made anew, the file goes to `run-<id>-2/`, then `run-<id>-3/`. |
| `.squirrel-conflicts/run-<id>/` | Where older versions of squirrel kept the version that lost a conflict between two machines. Nothing new goes there, and [the files in it stay](/squirrel/guides/upgrading/#before-you-update). |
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

An [`offload`](/squirrel/guides/offloading/) writes its run and start time as
`last_offload` into the `.squirrel-volume` marker of the machine's own folder,
before it removes a file. It refuses when it can't. An index that doesn't know that
run is an older copy, or belongs to another installation, and lists files which the
offload removed. Its next sync or offload then forgets what it
[agreed on](/squirrel/guides/peer-sync/#deleted-files) with the other machines, so that
no machine takes those files for deleted ones. A sync that forgets adds its own run to
`last_offload`, and the next offload starts the entry anew.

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
