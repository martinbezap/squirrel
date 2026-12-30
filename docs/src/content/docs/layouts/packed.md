---
title: Packed
description: An append-only layout that stores large files one object per content hash and bundles small files into immutable tar.zst packs.
---

By default a destination [mirrors](/squirrel/layouts/mirror/) the volume's tree.
A `local` or `sftp` destination can instead use the **packed** layout: an
append-only store that names content by hash and never rewrites or moves it.
Large files land as one object each. Small files are bundled into a few
big archives, which spares the destination a great many small writes.

```toml
[destinations.archive]
type      = "sftp"
host      = "archive.example"
user      = "backup"
root      = "/data"
encrypted = false
layout    = "packed"

pack_threshold = "1MiB"   # smaller files are packed; this size and above land as objects
pack_size      = "128MiB" # target size of one pack before it is closed
zstd_level     = 3        # 1 fastest … 4 best
```

Without them, `pack_threshold` is 32 MiB, `pack_size` 128 MiB and `zstd_level` 3.

With `pack_threshold = "1"` every non-empty file is stored as an object of its
own.

## What the destination holds

```
<dest.root>/
  objects/<blake3>          # one large file's raw bytes, shared by all volumes
  packs/<pack-key>          # a tar.zst archive of small files
  packs/map-<run>           # which pack holds the files run <run> lists
  pictures/index/run-<run>  # what run <run> changed in the volume "pictures"
```

These are the names with `encrypted = false`. With `encrypted = true` every file
is encrypted, and keyed hashes name the objects, the packs and the volume's
directory, showing no content hash and no volume name. See
[Encryption](/squirrel/layouts/encrypted/).

- **`objects/<blake3>`** — each content is stored **once** per destination,
  however many paths or volumes share it. A rename or a reorganisation changes
  only the path mapping: nothing is uploaded again.
- **`packs/<pack-key>`** — small files, sorted by hash into a tar archive and
  compressed with zstd. The name is the BLAKE3 of the compressed bytes. Content
  the destination already holds is not packed again.
- **`packs/map-<run>`** — the run's [placement map](/squirrel/reference/formats/#placement-map-format):
  which pack holds each content the run names, and each one in a pack that an
  earlier, failed run left.
- **`<volume>/index/run-<run>`** — the run's
  [manifest segment](/squirrel/reference/formats/#manifest-segment-format): the
  path changes of one volume. Replaying the segments in run order gives the
  volume's path-to-content mapping, now and at any earlier run.

The volume's `.squirrel-volume` marker and its
[index snapshots](/squirrel/configuration/index-snapshots/) sit beside `index/`.

## What a push sends

A push sends what changed since the last successful sync, and every present file
whose content the index records neither as an object nor in a pack on this
destination. A change also counts when the run that recorded it, such as a sync
from another machine, had not ended when that sync started. So files the
destination is missing from those records arrive with the next `squirrel sync`,
also when nothing changed locally. A file that landed without a
[fingerprint](/squirrel/guides/verification/#fingerprints) is recorded, and isn't
sent again. The run counts as
changed in the [run history](/squirrel/concepts/runs/), `--dry-run` reports
these files too, and the run's manifest segment still lists only the changed
paths: earlier segments map the others.

Before a push leaves a file out because the destination records it, squirrel
lists `objects/` and `packs/` at the root and looks for every recorded object and
pack, at the size it has there, which on an encrypted destination is that of the
encrypted file. Each one the root lacks loses its verified mark, so
[`offload`](/squirrel/guides/offloading/) no longer deletes a file on its word,
and taking that mark
[raises the destination's alarm](/squirrel/guides/verification/#a-mismatch-latches-an-alarm).
If a present file of the volume needs one, the push is also refused before it
sends anything. `--dry-run` is refused the same way, and writes nothing.
[Repairing a lost object or pack](/squirrel/guides/verification/#repairing-a-lost-object-or-pack)
has the ways back, and what to restore before you reset the destination.

After [`squirrel destination reset`](/squirrel/guides/disasters/#resetting-a-wrecked-destination)
on a root that kept its files, the next sync therefore sends and records every
present file again; offloaded files, removed here to free up space, are not sent. Small files are bundled anew: a bundle identical to an earlier
pack takes the same name, and any other lands as a new pack beside the old ones.
After a damaged or missing object or pack, follow
[Repairing a lost object or pack](/squirrel/guides/verification/#repairing-a-lost-object-or-pack).

## How it is written

Objects land in batches of up to 64, several at once
([`concurrency`](/squirrel/reference/configuration/#common-keys)). Packs, the map
and the segment land one at a time. Each file:

1. streams into `<volume>/.squirrel-staging/run-<id>/` while BLAKE3 hashes the
   bytes sent, and is refused if they no longer match the index; it is then
   flushed to stable storage;
2. is checked before it gets its name: read back through BLAKE3 on a `local`
   disk, hashed by the server's `sha256sum` (or the command
   [`hash_algo`](/squirrel/guides/verification/#fingerprints) names) on `sftp`;
3. is renamed onto its name. A file already at that name is never replaced:
   squirrel checks that it holds the right bytes, or fails;
4. counts only after a second flush has made the rename durable.

A first push needs [`--init`](/squirrel/guides/syncing/#first-use-and-the-squirrel-volume-marker),
which writes the volume marker and, on a `local` disk, creates a missing root.

## When a run counts

A run succeeds only when every object, every pack, the map and the segment have
landed. Each object and pack is recorded as soon as it has landed, so a failed run
keeps what it sent: the next run sends only what is still missing,
[`verify`](/squirrel/guides/verification/) already checks the rest, and the next
successful run's map lists those packs.

A run that dies between a landing and its record leaves a file no record names.
A later push of the same content finds it at its name, checks it and records it.
If the content changed in between, the file stays unused and does no harm.

The [durability evidence](/squirrel/guides/offloading/) advances when, on top of
that, every file of the volume has a
[fingerprint](/squirrel/guides/verification/#fingerprints) on the destination,
and so does every earlier one the destination still records an upload of.
One fingerprint per pack covers all the files inside it.

While a file has none, the evidence is recorded as `presence+size`: this machine
offloads only the files with a fingerprint of their own. An sftp server that runs no hash command takes every file
all the same, but fingerprints nothing. The run succeeds with a warning, and the
destination cannot free space through [offload](/squirrel/guides/offloading/). A
hash command added later does not fingerprint those files. See
[servers without a hash command](/squirrel/guides/verification/#servers-without-a-hash-command).

## One machine pushes a volume

One machine pushes each volume to a packed destination. Two would mix their run
numbers in the volume and rotate each other's index snapshots away. The volume's
`.squirrel-volume` marker names the node that wrote it, and a push from an index
of another node is refused, with `--init` too. A marker without a node name
passes.

A machine that replaces the old one
[restores its index](/squirrel/guides/disasters/) with
`squirrel restore --whole-computer --from <destination>`, which keeps the node name, and pushes
on. That takes an [index snapshot](/squirrel/configuration/index-snapshots/) at
the destination. There is none with `[backups] cloud = false`, or when no sync
there has succeeded. Then, and for any other machine that should push the same
volume, the way out is a destination `root` of its own, which gets everything
uploaded again. Machines that push their own volumes can
[share a root](/squirrel/guides/disasters/#two-machines-on-one-root).

An index takes its node name from
[`node_name`](/squirrel/reference/configuration/) when it is created. Changing the
setting later does not rename it.

## Using it

- **Choose the layout when the destination is first used.** A mirrored
  destination can't be switched to packed, or back, in place: declare a new
  destination with a root of its own, or reset this one first and only then point
  it at a fresh root. A push that finds the other layout's history
  [refuses](/squirrel/guides/verification/#a-sync-refused-a-destination).
- **`--dry-run` previews the push:** the objects it would upload and their bytes,
  and how many files it would bundle into about how many packs. It writes
  nothing.
- **[`squirrel restore`](/squirrel/guides/restore/#packed-destinations)** finds
  each path's content in the local index, fetches each pack once for all the
  files it needs from it, and checks every file against its BLAKE3 before writing
  it.
- **[`squirrel verify`](/squirrel/guides/verification/)** re-checks every
  recorded object and pack.
- **Without squirrel,** the
  [formats](/squirrel/reference/formats/#disaster-recovery-without-squirrel) are
  simple enough to recover files with standard tools. An encrypted destination
  has [its own steps](/squirrel/layouts/encrypted/#getting-files-back-without-squirrel).
