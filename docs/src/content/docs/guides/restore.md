---
title: Restoring
description: Pull a volume back from a destination or another machine, with every file checked against its BLAKE3 on the way down.
---

`squirrel restore` pulls a volume back from one of its destinations, or from
another machine that squirrel [syncs](/squirrel/guides/peer-sync/) it to.

```sh
squirrel restore pictures --from nas
squirrel restore pictures --from nas --to /tmp/pictures-restore
squirrel restore pictures --from nas --in-place 2024 notes/todo.txt
```

It takes the **volume name** and brings back the whole folder, or only the
[files and folders named after it](#single-files-and-folders).

A restore brings back every path the index records as `present` or `offloaded`,
that is removed here to free up space.
A path that is `missing` (it left the disk without squirrel deleting it) or
`superseded` stays out, except a missing file that you
[name](#single-files-and-folders), one that an earlier restore
[couldn't bring back](#a-restore-that-didnt-finish), or one whose newer version a
machine holds [after an older index](#from-another-machine). A file which you
offloaded and [deleted elsewhere](#offloaded-files-that-were-deleted-elsewhere) stays out
too. A file
[offloaded](/squirrel/guides/offloading/) before the chosen destination ever
received it can't come back from there: the restore names it as failed and ends
`partial`.

## Single files and folders

Paths after the volume name narrow the restore to the files at those paths and
every file below a named folder. They are relative to the volume, as for
[`offload`](/squirrel/guides/offloading/), and `.` names the whole folder. No
other file of the folder is read or changed, but for the
[files beside a database](#sqlite-databases). They come back into a folder that
holds files without a flag, and nothing there is replaced: a path that holds
other content stays and is named as failed, also by `--dry-run`, and the restore
ends `partial`. A path that already holds the right content counts as correct.
[`--in-place`](#restoring-in-place) replaces the files that differ, and keeps the
old ones in the folder, under `.squirrel-restore-history/run-<id>/`. The rest is
as for the whole folder, except:

- A deleted file comes back when you name the file itself, also after an index
  run recorded it as `missing` or a sync passed the deletion on. From a destination,
  this machine must have had the file, and naming its folder leaves it out. From the
  hub, [more comes back](#deleted-files-from-a-machine).
- From a machine, naming a folder also takes the files in it which this index records
  as `missing` and the machine still has, in the machine's version. So a folder that you
  deleted by mistake comes back with `--from <hub>` while its deletions still wait.
- A path with no file to restore fails the restore before it writes any file.
- A missing or empty folder without a marker isn't started for named paths, since
  `squirrel index` would then record all other files as deleted. `--dry-run`
  refuses this too. Restore the whole folder, or take the files with
  `--to <folder>`.
- A rebuilt machine's syncs to its hub stay refused until the whole folder was
  restored.
- From a machine, a file that the machine holds and this index doesn't is taken
  when you name that file itself. Below a named folder it is left out, with the
  usual warning.
- A mirror restores a file from its history too, once a sync moved it there. A
  mirror that this index has no record for is read as it is now.
- A file that no longer is at its path, such as one a laptop added and deleted
  again between two backups of the hub, comes back with its last version when you
  name it. That also works with an index installed from a snapshot.
- On a disk that ignores case, a name that differs only in case is the same
  file. With `--in-place`, naming the old spelling of a renamed file replaces the
  renamed one, which moves to `.squirrel-restore-history/`. Without it, and in
  another folder given with `--to`, it stays and that path fails.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--from <name>` | the volume's only `sync_to` entry | A destination, or a machine under `[nodes]`, to pull from. A machine needn't be in `sync_to`. |
| `--to <path>` | volume's declared path | Local target path. In a folder other than the volume's, no file is replaced: a path that holds other content is named as failed, also by `--dry-run`, and the restore ends `partial`. A path that already holds the right content counts as correct, so you can run the same restore again. |
| `--dry-run` | off | Preview what the restore would fetch without transferring. |
| `--in-place` | off | Replace files in the volume's folder. Needed to restore a whole folder that holds files. See [Restoring in place](#restoring-in-place). |

## From another machine

With a machine under `[nodes]`, `--from` fetches the files from that machine's
agent, over the connection a sync uses, so this machine needs no open port. Each
file is checked and put in place as from a destination, and `--to`, `--in-place`
and `--dry-run` mean the same. A dry run asks for the list and transfers
nothing.

```sh
squirrel restore photos --from nas --in-place
```

Which files it fetches depends on what this machine's index knows:

- **A folder new to the index**, one it has never synced anywhere and offloaded
  nothing in: every file that the other machine holds for it, except the
  [files beside a database](/squirrel/guides/peer-sync/#a-database-that-a-program-has-open). This
  [rebuilds a lost machine](/squirrel/guides/disasters/#rebuilding-a-machine-from-its-hub).
- **Any other folder:** the `present` and `offloaded` files of this index, as
  from a destination. After a whole-computer restore or `db restore` with an older copy of the
  index that holds a sync of this folder to that machine, the machine's version of
  a path is taken where it came with a sync of this machine that the copy doesn't
  have. It is the newer one, also of a file that had gone back to earlier content.
  A file with other content indexed since keeps the index's version. One that an
  index run has recorded as `missing` comes back only while it is still gone from
  the volume's folder, also with `--to`, in content the index has never seen,
  from a sync made after the index first saw the version it records.

  Everywhere else the index's version is taken. A warning counts the paths where
  the other machine holds other content, and another the files the index doesn't
  have, and each names a few. The next sync with that machine brings those that this
  index never listed, unless their content was offloaded here. The machine's version
  can still be the newer one, when another machine or that machine itself put it
  there, or when the index copy, also of an index built anew, holds no sync of this
  folder to that machine. It stays on its disk: copy what you want from there before
  you sync to it again.

The other machine finds each file by its content, so a file renamed there is
still found. A file that it can't send is named, and the restore doesn't end as
a success. Three failed transfers in a row, a refused token or a full disk end
the run, and a transfer that gets no byte for ten minutes is broken off. Run the
same command again to fetch what is still missing. Where the other machine now
holds other content at the path of such a file, the error says that it holds
another version there.

A warning counts the files that the other machine's index records as `missing`;
`squirrel query --missing` on that machine names them. A warning also says when
the machine lists no file of the folder, because its index holds none. If its
disk has them, run `squirrel index <folder>` there first.

Both machines need a version of squirrel that knows this. Every machine with a
token can list and read every folder of the machine it has the token for.

### Deleted files from a machine

A named path also brings back what was [deleted](/squirrel/guides/peer-sync/#deleted-files)
and is in that machine's history, whether or not this machine ever had it:

- a deleted file, or
- every deleted file below a folder of which the other machine has no file left.

A named folder that still has files there keeps its deleted files away. A warning counts
them and names a few; name a file, or a folder below of which nothing is left, to bring it
back. A restore without a path, or of `.`, brings back no deleted file, and a warning
counts the files that the index records as `missing`.

In the folder itself, a file restored this way counts as put back on purpose: the next
index run and sync send it, and every machine gets it again. With `--to` you get a copy,
and the file stays deleted. When the other machine's copy is damaged or gone, the file is
named as failed and nothing is written at its path. When this machine's index, or the
other one's, is older than their last sync, the restore writes nothing and asks you to
sync first.

### Offloaded files that were deleted elsewhere

You offloaded a film on the laptop, and later deleted or renamed it on the desktop. The
laptop's next sync hears of that. From then on a restore of the whole folder, or of a
folder above the film, leaves it out, from a machine and from a destination, so it doesn't
return to every machine. But from a machine, naming a folder of which it has no file left
brings these files back too, as [for deleted files](#deleted-files-from-a-machine). A
warning counts the files left out and says how to get one:

```
  warning: 1 file(s) which were offloaded from this machine were deleted or renamed elsewhere since, such as "films/film.mov": they are left out. To bring one back, name it, as in `squirrel restore videos <file> --from nas`. A renamed one comes back by its new name, from a machine that has it; its old name would add a second copy
```

Name a deleted file and it comes back, and counts as put back on purpose. For a renamed
one, name its new name, with `--from` a machine that has it: the old name would put both
names on every machine. A restore takes it without being named from the machine on which
it was put back: one that has a file at that path again, and with which this machine knew
the path as deleted. With two hubs, the one that never heard of the deletion may still
have the file, and a restore from it leaves it out. The folder doesn't wait for the files
left out.

A restore knows of the deletion only after this machine has synced with a machine that
passed it on. Before that, the file comes back, and the next sync removes it again.

## A missing or empty folder

If a volume lies on a disk of its own, mount that disk first. Otherwise a volume
whose folder is gone or empty needs nothing first: `restore` creates the folder
and writes its `.squirrel-volume` marker, which notes that the restore is
[unfinished](#a-restore-that-didnt-finish). A folder that holds files without a
marker is refused: move them elsewhere first, or restore with `--to`.

When a restore or an index run writes a new marker, the files which this index already
records as `missing` are not deleted on another machine, even where no sync had passed
their deletion on. They stay on the others, and
[naming one](#single-files-and-folders) brings it back here. In an archive the next sync
brings them back. An index run that writes a new marker, as after you copied the folder to a
new disk without it, also forgets the rest of what this machine last shared with the
others, at [the same cost as after a killed
offload](/squirrel/guides/peer-sync/#after-an-older-index-was-installed).

`squirrel index` refuses a folder of an indexed volume too, when it has no marker
and holds none of the volume's files, so a new or unmounted disk is never recorded as
having lost them all.

A folder that was emptied but kept its marker is taken as it is: the next index
records the files as `missing`, and on a machine that others sync to it
[warns that they are gone](/squirrel/guides/peer-sync/#a-file-that-vanishes-from-the-hub).
An encrypted destination then restores
nothing, and the report warns with the number of files recorded as deleted. An
index snapshot from before brings them back:
`squirrel restore --whole-computer --from <destination> --snapshot <name> --execute`.

## Verification on the way down

A restore hashes every file with BLAKE3 as it arrives and refuses one that does
not match. The exception is a mirror restored without an index, where a file that
no receipt names has nothing to be checked against (see [Mirrors](#mirrors)).

Every restored file lands through a temporary file beside its path, which is
flushed and then renamed to it, never over a file, so a restore that stops
halfway never leaves a truncated file behind. A restored file doesn't get its
[old permissions](/squirrel/start/hub-and-laptop/#what-a-copy-doesnt-keep) back.

Two names the target disk holds as one file, such as `Photo.jpg` and
`photo.jpg` on a disk that ignores case, can't both be restored there: restore
reports the second as failed. Restore to a disk that tells the names apart to get
both. From a mirror, restore writes the offloaded files first, so an offloaded
file gets the name. The same order decides there between a file `d` and a path
under a folder `d`: with `--to`, the offloaded one lands. In place, move what is
in the way aside and run the restore again.

## Restoring in place

To avoid clobbering current data, a restore of the whole folder is refused when
the folder holds files. `--in-place` permits it, and lets
[named paths](#single-files-and-folders) replace files too.

A restore that replaces a file in the volume's folder first moves it to
`.squirrel-restore-history/run-<id>/`, mirroring the append-only
[`.squirrel-history`](/squirrel/layouts/mirror/) behavior on the sync side. That
covers edits which no sync has carried yet. A file saved at the very moment the
restore replaces it stays at its path: the restore names it as failed, and the
version from before the save is in that history. The report says how many files on
disk were replaced or moved away and in which folder the old ones are. A `--to`
that leads to the volume's folder, also through a link, is a restore into that
folder.

A restore into the volume's folder and an
[offload](/squirrel/guides/offloading/) of it exclude each other: the second one
to start is refused.

### A restore that didn't finish

A restore of the whole folder into the volume's folder notes in the
`.squirrel-volume` marker what it reads from, and takes the note out when it ends
as a success. A restore that fails, is interrupted or is killed leaves it, also
one that placed no file. From a machine that can't be reached, a restore into a
missing or empty folder without a marker creates and notes nothing, and
`squirrel index` still refuses that folder. While the note is there:

- an index records no file of the folder as `missing`, since it may be one that
  isn't restored yet. New and changed files are recorded as usual.
- a sync sends no deletion of this folder, so no machine loses a file.
- `squirrel status` reads amber and names the command that finishes the restore,
  as do `squirrel index` and the [terminal interface](/squirrel/reference/cli/#squirrel-tui).

The agent can keep running. Run the same restore again, with `--in-place`, to
bring back the rest. A file that you delete in the folder meanwhile comes back
with it, so delete it once the restore is done.

A restore that works through its whole list, and can't bring back only files
which the destination or machine lacks or has only damaged, ends the waiting by
itself, still names them and doesn't end as a success. It records them as
`missing` and never passes that on as a deletion. A later restore tries them
again, and a sync brings one back once the machine it syncs with has it again.
On a machine that others sync to, they also count as
[lost](/squirrel/guides/peer-sync/#a-file-that-vanishes-from-the-hub). A file
with a [tombstone](/squirrel/reference/cli/#squirrel-tombstone) is one of these,
and every restore of the folder names it.

Any other failure keeps the folder waiting: a broken connection, a full disk, a
file in the way or one that can't be read. So does a machine whose own folder has
no marker, as with a disk that isn't mounted there, and one that can't look at,
open or read a file; in the last case the restore goes on with the other files.
A file that a destination or machine can't read keeps the folder waiting for as
long as it is there, so move it away from there and restore again.

A restore of named files, one into another folder with `--to` and `--dry-run`
note nothing.

### SQLite databases

SQLite keeps files beside a database, named after it with `-wal`, `-shm` or
`-journal` added. They belong to one version of it, and a program that opens
another version works them into that and breaks it. So also without `--in-place`,
and in a folder given with `--to`:

- Where a restore brings the database, those on the disk move to
  `.squirrel-restore-history/` first.
- Where the disk holds a database that the restore neither replaces nor finds
  right, those of the backup stay out and are named as failed. So it is for a
  database that you didn't name, or whose copy is damaged or doesn't arrive.

Close the programs that have files of the folder open before a restore: what they
save afterwards can fail, or go into the old files in the history.

## Mirrors

- **With an index** that holds present or offloaded files for the volume, each
  such path is fetched by its path and its bytes are checked against the
  index's BLAKE3 as they stream; bytes that differ are never written. A path that
  already holds its indexed bytes is left alone and counted as already correct.
  When the path's own copy is gone or changed, restore takes the same content
  from any other copy the index records on the mirror, live or in
  `.squirrel-history/`, and checks it the same way. So two files with the same
  content, a folder that a file replaced, and a name that changed only in case
  still come back. A path with no good copy anywhere is reported as failed.
- **Without one** — a fresh machine, before or instead of
  [`squirrel restore --whole-computer`](/squirrel/guides/disasters/) — restore walks the mirrored
  tree, leaving out `.squirrel-history/`, `.squirrel-index/`,
  `.squirrel-staging/` and the marker. The mirror's
  [receipts](/squirrel/layouts/mirror/#how-a-mirror-is-written) name the content
  each path last held, so every file a receipt names is checked against it and
  refused if it differs. A file no receipt names (one squirrel did not write) is
  restored unchecked, and the run's warnings count them. Where the target already
  has a file of its size at the path, restore reads the mirror's file to compare,
  also with `--dry-run`, so a repeated restore finds the file correct. The `._` files macOS
  keeps beside each file on an exFAT or FAT disk hold that file's extended
  attributes; restore leaves them out and counts them in one warning.

## Encrypted destinations

An [encrypted](/squirrel/layouts/packed/) destination has no mirrored tree to copy,
so restore works from the **local index**:

1. Each path is resolved to its content BLAKE3 in the index. A path that already
   holds its indexed bytes is left alone and counted as already correct.
2. The index says where that content is: an object of its own under `objects/`,
   or a member of a `tar.zst` pack under `packs/`.
3. Each pack is fetched **once**: one download serves every file that needs it,
   and an object or pack that no path needs is not fetched.
4. Every object and pack member is **hashed with BLAKE3 and compared** before it
   is written, so a misplaced or corrupted byte is refused rather than restored.

The restore needs the key file, `key.txt` beside the config. Every key in it is tried, so
files written before a key was replaced open too. A pack that is cut off or
damaged part way still gives the files ahead of the damage.

:::note[Restoring when the local index is lost]
If the index is gone, first restore it with
[`squirrel restore --whole-computer`](/squirrel/guides/disasters/), or recover the data directly
from the
[on-disk format](/squirrel/reference/formats/#disaster-recovery-without-squirrel).
For an encrypted destination, first save your recovery kit as `key.txt` beside
the config.
:::

## Restoring the index too

For a whole computer that is gone, remember that squirrel rides an
[index snapshot](/squirrel/configuration/index-snapshots/) along to its
destinations under `.squirrel-index/`. A destination holds the data *and* the
index that explains it — use [`squirrel db restore`](/squirrel/reference/cli/#squirrel-db)
to swap that snapshot in as the live index, or let
[`squirrel restore --whole-computer`](/squirrel/guides/disasters/) do both. On an encrypted
destination the snapshot is encrypted too; `squirrel restore --whole-computer` opens it with your
key file.
