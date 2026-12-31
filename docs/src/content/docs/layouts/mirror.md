---
title: Mirror
description: A mirror keeps the volume's folder tree at the destination, readable like any folder, with overwrites preserved under .squirrel-history.
---

A `local` or `sftp` destination with `format = "mirror"` keeps a tree shaped like
your volumes, which you can open and browse like any folder:

```toml
[destinations.usb]
type   = "local"
root   = "/Volumes/usb/squirrel"
format = "mirror"
```

```
<dest.root>/
  pictures/
    2024/cat.jpg
    .squirrel-history/run-7/2024/cat.jpg     # prior content of cat.jpg
    .squirrel-index/run-12                   # receipt: what run 12 changed
    .squirrel-index/index-20260604T120000.000Z-run-12.db   # global index snapshot (ride-along)
    .squirrel-staging/                       # in-flight writes
  docs/
    invoice.pdf
    .squirrel-history/run-9/invoice.pdf
```

## How a mirror is written

A push plans from the index, not from a fresh walk of the disk. It sends the
changes recorded since the destination's last confirmed run, and those of a run
that had not ended when that one started, such as a sync from another machine. It
writes the changed paths in batches of up to 64 files, several at once
([`concurrency`](/squirrel/reference/configuration/#common-keys)). For each
batch it:

1. streams every file into `.squirrel-staging/run-<id>/`, hashing the bytes as
   they go, and refuses a path if they no longer match the index; then it
   flushes the batch to stable storage;
2. checks every staged copy before it goes further: on a `local` disk it reads
   it back through BLAKE3, past the page cache where the system allows, and on
   sftp it has the server hash it with `sha256sum`. It refuses a path whose
   copy gives another hash;
3. moves whatever each path holds into `.squirrel-history/run-<id>/`;
4. renames each staged copy onto its path. The rename never replaces a file.

squirrel records each move before making it, and confirms it only once a flush
has made it durable, so the next push finishes or withdraws whatever a crashed
or unplugged push, or a power cut, left half done. Every successful
push leaves a **receipt** at `.squirrel-index/run-<id>`: the run's changes in the
[manifest segment format](/squirrel/reference/formats/#manifest-segment-format),
so the mirror can be checked without the index. A push that finds no receipt for
the last success it recorded refuses, unless the root is empty and squirrel holds
no records for it. That refusal
[takes the proof](/squirrel/guides/verification/#a-sync-refused-a-destination)
from every copy recorded there, so offload frees nothing on their strength until
`squirrel verify` has confirmed them again. A volume's first push refuses too when
its directory already holds files squirrel has no record of writing. So a mirror
starts on a fresh root, or one whose files you moved away: squirrel does not adopt
a tree some other tool wrote. Where squirrel still records uploads there,
[reset the destination](/squirrel/guides/disasters/#resetting-a-wrecked-destination)
first, because the reset names the offloaded files (removed here to free up space) that
exist only there, and only
then move the files at its root away or point at a new one. If the tree
is a squirrel mirror whose index you lost, restore the index from it with
[`squirrel restore --whole-computer --from`](/squirrel/guides/disasters/) instead: the index
snapshots and receipts on the mirror let the next push carry on where the last
one stopped.

On sftp, squirrel checks the server's host key against `known_hosts` and refuses
a server it does not know (see [sftp keys](/squirrel/reference/configuration/#sftp)).

Whoever can read a mirror can read your files and their names. Choose
[`format = "encrypted"`](/squirrel/layouts/encrypted/) where that isn't
acceptable.

One sync of a volume to a mirror works at a time. A second one is refused as
already running. That also holds when the first one's run has been
[marked failed](/squirrel/concepts/runs/#ending-a-run-by-hand) while its process
still works: the second one waits a few seconds, then refuses because another
process still works there. A sync that finds
its own run ended before it could start does nothing.

### Names a disk can't tell apart

Disks formatted APFS or HFS+ (macOS), exFAT or NTFS treat `a.jpg` and `A.jpg`
as one name, and APFS and HFS+ also treat a composed `é` and an `e` followed by
a combining accent as one. Before its first write, each push checks how the
destination compares names with one small file in `.squirrel-staging/`.

- When two of your files have names the destination can't tell apart, or one
  file's name matches the other's directory, only one of them is written: the
  one already on the destination, otherwise the first by name. The other is
  left out and nothing moves for it, every other file still lands, and the run
  fails with a warning naming both spellings. Rename one of them, index, and
  sync again.
- A file you renamed only in case moves from its old spelling into
  `.squirrel-history/` and lands under the new one.
- A directory keeps the spelling it was created with: after you rename
  `Photos/` to `photos/`, the files land inside the existing `Photos/`.

## Append-only history

`.squirrel-history/run-<run-id>/` holds the prior bytes of every file a sync run
replaced. They are moved there first, never deleted.

- Anything found at a path squirrel is about to write moves there, including
  bytes squirrel did not write. The run names each one in a warning and in its
  audit trail.
- It is **filtered out** of all subsequent comparisons, so it does not grow
  listing time or get uploaded back.
- Of a directory literally called `.squirrel-history` in your source volume, only
  what lies in `run-…` folders is copied. Anything else is filtered (with a
  warning), to keep the reserved name out of the destination tree by accident.

A sync also copies the folder's own `.squirrel-history/` to the mirror, at the
same paths, so [old versions are in the backup too](/squirrel/reference/on-disk-layout/#the-history-goes-to-the-backups).
Where a name is already taken by a file squirrel has no record of, that file
moves aside first.

Files removed locally remain at the destination.

## Verification

A push hashes every file with BLAKE3 as it streams out and confirms each written
path's size and mtime. What else backs it depends on where the mirror lives:

- **On a `local` disk**, every copy is flushed to the disk, then read back in
  full through BLAKE3 before it is committed, and the match is recorded as the
  copy's fingerprint. Once every file of the volume has such a copy, the run
  advances the destination's durability evidence as `fingerprint-verified`. A
  local mirror can therefore be named in
  [`offload_requires`](/squirrel/guides/offloading/).
- **On sftp**, the server's `sha256sum` hashes every copy before it is
  committed, and a hash that matches the bytes sent is recorded as the copy's
  SHA-256 fingerprint. The mirror then advances as `fingerprint-verified` and
  can be named in `offload_requires` like a local one. On a server that gives
  no hash, the push succeeds with a warning and the run advances as
  `presence+size`: `squirrel verify` downloads those copies and
  [reads them back](/squirrel/guides/verification/#a-mirror-on-sftp), and no
  file counts for offload before that. Your file names never go on a server
  command line.

[`squirrel verify`](/squirrel/guides/verification/#mirrors) re-checks a mirror,
on demand or on the agent's `verify_every` cadence.

Copy a mirror to a new disk with the times of its files. Otherwise no copy counts
until `verify` ran and `sync` wrote each again, beside the old one. An offloaded
file reads as lost until you `restore`, `index` and `sync` it: don't give it a
tombstone.

## Index snapshots

`.squirrel-index/` holds the [index snapshots](/squirrel/configuration/index-snapshots/)
ridden along after each successful sync, and the mirror's receipts. Like
`.squirrel-history`, it is filtered out of all sync and restore transfers and
from peer-sync.

## When to use another format

Mirror keeps the destination browsable and identical to your source tree. Reach
for [`format = "encrypted"`](/squirrel/layouts/encrypted/) when you need:

- **Encryption**, so that only you can read what the destination holds
- **Many small files bundled, each content stored once** —
  [packs and objects](/squirrel/layouts/packed/)
