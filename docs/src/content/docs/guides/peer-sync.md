---
title: Peer sync
description: Inspect node-sync state and exchange peer metadata — the watermark transition log and pulling a peer's destination durability vectors into the local index.
---

`squirrel peer-sync` inspects node-sync state and exchanges peer metadata between
squirrel nodes. On its own it prints help — the behavior lives in its
subcommands.

```sh
squirrel peer-sync
```

Peer sync brings the new files, edits and deletions of another squirrel node here, and
sends it this machine's, as far as the folder's [mode](#archive-and-mutable-folders) lets them. That node counts for
[offload](/squirrel/guides/offloading/) as a target of its own.
[`squirrel verify <node>`](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file)
asks that node later whether it still holds the files you offloaded because it had
them. The nodes also share durability evidence about destinations, so
[`squirrel status`](/squirrel/reference/cli/#squirrel-status) shows what a target
only a *peer* pushes to holds.

Name the node in `sync_to` on one of the two machines only: its syncs do both
halves. Once files have crossed, a sync that the other machine starts fails with an
error 500. A copy on the other node has
[other permissions](/squirrel/start/hub-and-laptop/#what-a-copy-doesnt-keep): a
file only you can read here is readable for others there.

## Archive and mutable folders

Each folder that machines sync has a **mode** on the machine which receives the syncs.
It says what a sync may do with a file that exists.

```toml
# in the hub's config
[volumes.pictures]
path          = "~/pictures"
mode          = "archive"
mutable_names = ["*.xmp", "catalog.lrcat", "*.lrdata/"]  # optional, only in an archive
```

- `mode = "archive"`: a file stays until [`squirrel delete`](#deleted-files).
- `mode = "mutable"`: edits and deletions travel to every machine.
- `mutable_names`: the files of an archive with these names are mutable all the same,
  such as the side files which a photo program rewrites. A pattern is compared with the
  file name alone, in any case. So a copy that a conflict made matches `*.xmp`, and
  doesn't match `catalog.lrcat`.
- A pattern that ends in `/` names a folder, such as `*.lrdata/` or `previews/`. Every
  file below a folder with that name is mutable, at any depth, and so is a copy that a
  conflict made there. A file that you move into or out of such a folder loses its old
  name on every machine.

There is no default. The hub refuses to sync a folder without a mode and names the
line to add, and the other folders of the same sync go on. Indexing, `status`,
`verify`, backups, restores and `offload` work without one. The hub's agent reads a
changed line without a restart. Before you change a folder from `archive` to `mutable`, sync
every laptop: a file that is missing on one and hasn't come back yet is then deleted
everywhere.

A laptop needs no line: it learns the mode with each sync. Where the hub syncs to a
machine that only receives, that machine is the hub of this sync and needs the same
lines. Each sync follows the mode of the machine it syncs to, so where two of them differ,
the order counts. When the machine with the archive is synced first, a file that you
deleted comes back. When the mutable one is first, the deletion goes on to the archive,
which moves its file to its history. Nothing is lost either way.

### An edit in an archive

In an archive, an edit never takes the place of the original. The sync from the machine
with the edit renames the edited file to `cat (edited on laptop, 29 December).jpg`, and
brings the original back to its name before it ends. That sync ends **partial** and names
the file. The other machines get the edited version as a new file. An edit of that copy is
named after the original too, so no name carries two labels. A file that
`mutable_names` makes mutable is edited like one in a mutable folder.

An edited [database](#a-database-that-a-program-has-open) that a program has open isn't sent. The sync
says so and ends **partial**, and the first sync after the program has closed it sends one
version. Until then the hub gets none of its newer versions, which also holds up `offload`
for the newer files of the folder: close the program, or name the file in `mutable_names`.

A machine replaces its unchanged copy of an archived file only when the hub answers that
it still has that version, in its history or at another name, as after
[a new version](#a-new-version-of-a-file-in-an-archive), and did not write another one over
it on its own disk. Without that answer the file here stays as it is, and the report says
why.

Change an archived file on a laptop, not on the hub. Where a file was changed on the
hub's own disk, the next sync of a laptop which has the original puts it back there, once
an index run on the hub has seen the change. The changed version is kept beside it under
the hub's name, and the report says so:

```
  cat.jpg was changed on nas itself. The original is back there, and that version is kept as cat (edited on nas, 31 December).jpg.
```

Every machine that syncs with the hub then gets the original under `cat.jpg` and the
changed version beside it.

- A laptop which edited the file too keeps its own version as one more file.
- Where no laptop has an earlier version, the changed one keeps the name.
- A laptop which offloaded or removed the original can't send it back, and its sync warns of
  the file:

  ```
    warning: cat.jpg was changed on nas itself, and the version that was offloaded or removed here is no longer at that name there. A machine that still has it sends it back with its next sync.
  ```

  For a removed file the warning comes once, because the same sync takes the hub's version.
  For an offloaded one it comes with every sync until the offloaded version is back under the
  name, as the original is once a laptop that has it has synced. A version which was itself a
  change on the hub may never get the name back. Then, as when no machine has the version any
  more, the warning goes away once the file on the hub is renamed or removed and an index run
  there has seen that.

- A change on the hub which also leaves a copy of the original under another name, as some
  photo programs do, counts as a rename where one index run sees both. The laptops then take
  the change, and the original stays in the copy.
- After two changes on the hub, a laptop which took the first and syncs before one with the
  original puts that first change back under the name, and calls it the original. The
  original takes its place with the next sync of a laptop which has it.
- A file which a program on the hub has open as a
  [database](#a-database-that-a-program-has-open) stays while it is open.

Where a sync says that the file here stays and names `squirrel index`, as where the hub's
copy of a replaced original is damaged, run it on the hub.

## New files and edits come here first

Each `squirrel sync` to a node begins with a **fetch**: it copies every file the node
holds at a path this machine never listed into the folder, and replaces each file that
was edited elsewhere since the two machines last had the same version, in an archive only
[on the terms above](#an-edit-in-an-archive). Then the push sends what this machine has. So machines that sync a folder with the same hub all get
each other's new files and edits: a laptop edits `plan.txt` and syncs, and a desktop
has the edit after its next sync. A [database that a program has
open](#a-database-that-a-program-has-open) waits, and the files that its program keeps
beside it stay where they are.

- The folder fills up with everything the hub has for it, so it needs room for
  all of that. A full disk ends the fetch, and the push goes on.
- A file you deleted or renamed here doesn't come back at its old name: the deletion
  [goes to the other machines](#deleted-files). Nor does an offloaded one. Another
  content does get that name here: the edit of another machine, or a different file.
- A fetched file is like one you copied in by hand. Once the push has ended, the sync
  indexes the folder, as `squirrel index --shallow` does, and lists the files. The
  next push covers them, and only then can [`offload`](/squirrel/guides/offloading/)
  free them. Where that index run fails, the report says `not listed yet` and why. A
  new file that you delete before it is listed comes back with the next sync. The
  same goes for a sync that is killed before it lists its files.
- A machine leaves alone every file with one of its
  [ignored names](/squirrel/reference/configuration/#ignored-names), on a Mac by default
  `.DS_Store`, in which a Mac keeps how it shows a folder: it neither sends such a file
  nor takes one. Set the same list on every machine. Where this machine sends a name
  that the hub ignores, the hub doesn't take the file, and the sync ends **partial** and
  names it. A partial sync counts for nothing with `offload`.
- Where the name of a new file is taken, also in other upper and lower case, or a link
  or a file stands where a folder is needed, the hub's file stays there and the report
  says so as `left on <node>`. So does a file whose content this machine offloaded under
  another name, and an edit of a file which you changed here since the last index run.
- Every file is checked against its hash before it gets its name. One that fails is
  reported as `not fetched`, the run ends **partial**, the push goes on, and the
  next sync tries again.
- You can index the folder while a fetch runs. A fetch waits up to five minutes for an
  index run or a received sync to end. After that, and at once where an offload, a
  restore or another fetch works on the folder, it stops with a line that says so, the
  push goes on, and the next sync fetches the rest.

A fetch reads the node's index, so a file saved or edited there by hand comes after an
index run there. The [agent](/squirrel/guides/agent/) logs how many files a sync
`fetched`, how many it `removed` here and `deleted` on the hub, why one ended partial
as `scheduler.incomplete`, and each warning as `scheduler.warning`.

### Where the replaced version goes

A version that a sync replaces or deletes moves to `.squirrel-history/run-<id>/`. The hub
keeps it there for good, and so does each machine that receives files from others.

Any other machine keeps it for a day, and then a sync removes it. A program that still has
the file open may write into it, and what it writes is not lost while the old file is
there.

- [`keep_replaced_for`](/squirrel/reference/configuration/#volumesname) under
  `[volumes.<name>]` sets the time. The default is `"24h"`.
- The first sync after that time removes the old file. Until then it takes its space on the
  disk. Without a sync it stays.
- Before the sync removes it, the hub has to read its own copy in full and find it good,
  and this machine reads the old file once more.
- `squirrel status` counts the old files that wait.
- On such a machine you may empty `.squirrel-history` by hand. A version that the hub
  doesn't have is then gone for good.

**A file that a program wrote into comes back** into the folder. It takes its old name if
that is free, as after a deletion. Otherwise it lands beside the file, under a name such as
`notes (edited on laptop, 29 December).txt`. The report says so, and the next syncs take it
to your other machines.

It comes back once the time has passed again, counted from the index run that saw the
change. The agent indexes before each sync. By hand, run `squirrel index` first.

**What a program writes is lost** in two cases:

- It kept the file open for longer than the time, and writes after a sync removed the old
  file.
- `keep_replaced_for` is `"0s"`. The old file then goes in the same sync, and whatever a
  program writes into it afterwards is lost. Set this only where no program writes into the
  files of the folder.

The old file stays longer than the time, and the report says why, in these cases:

- The file was edited on the hub itself, so the hub has only the new version. An archived
  file isn't replaced at all then.
- The hub's copy is damaged or can't be read, and it has no other good one in the folder.
  The hub's agent logs the file as `sync.held.no_good_copy`, and the next
  [full index](/squirrel/guides/indexing/#reading-every-file-on-a-schedule) there finds
  the damage.
- The hub gave no answer. It gets ten minutes, and longer for a large file.
- The hub sees this folder as its own, as where the folder is the hub's one over a network
  share, or it can't say. It would read the very file to remove, so no old file of the
  folder leaves this machine. For that the sync makes an empty folder, asks the hub about
  it and removes it again.
- The old file is a database that a program has open.
- A program wrote into the original that `squirrel replace` moved here, before the
  command's index run had listed it. Squirrel takes what was written for part of the
  original, a version the hub doesn't have, so the file doesn't come back by itself.

Where the hub doesn't have the version, the report gives the command which puts the old
file back into the folder, under a free name, so that the next sync sends it to the hub.

A large file takes the hub minutes to read. The sync waits for it, and meanwhile you can
index the folder here, and other machines can sync with the hub.

### An old copy never replaces a newer version

In a mutable folder an edit replaces the version it was made from. For that, each machine remembers for
every file which version it and the hub last both had. When this machine sends a version
that the hub had there before and has replaced since, the hub leaves its file alone. The
report names the file as `behind`, the run ends **partial**, and the next sync brings the
hub's version. In an archive that holds while the hub still has your version somewhere.
Where it has it nowhere, the original [returns](#an-edit-in-an-archive), or your version is
kept beside the hub's.

- **To go back to an earlier version** in a mutable folder, put it at its name and sync.
  It replaces the later one if this machine had that one, as with any edit.
- **Other bytes with the same size and modification time are damage**, because an edit
  changes one of the two. Damage never replaces a file. When the hub's file is damaged,
  the next sync from a machine with the good one brings it back, and the hub moves the
  damaged one to its history. When the file here is damaged, both are kept, as in a
  [conflict](#the-same-file-edited-on-two-machines). A file that was cut short counts as
  an edit, also with its old time.
- The same `behind` comes where a folder has taken the place of the file on the hub, or a
  file that of a folder above it. It then stays so at every sync until you move the old
  file away here.

### The same file edited on two machines

Squirrel keeps both versions side by side, under two names. The version that reached
the hub first keeps the name. The other gets one that says where it comes from:

```
plan.txt
plan (edited on laptop, 29 December).txt
```

The machine that comes second renames its own file, and its run ends **partial**. In a
mutable folder its next sync brings the first version; in an archive the same sync does.
The other machines get both. Nothing is blocked meanwhile. Compare the two files, keep
what you need in one of them, and delete the other: by hand in a mutable folder, with
[`squirrel delete`](#deleting-with-squirrel-delete) in an archive.

- The same happens when two machines each add a file under the same name.
- The same change on two machines is no conflict.
- If the name is taken, it gets a number: `plan (edited on laptop, 29 December, 2).txt`.
- The machine keeps its file at its name until the hub has the copy. The next sync ends
  what a dropped one began.
- A file added or edited on the hub counts like one of another machine, also before an
  index run has listed it there.

### After an older index was installed

When this machine's index or the hub's comes from an earlier copy, the machines no longer
know which version they last both had. The sync notices this and says so. Files that are
the same on both stay as they are. An old copy here is `behind` and replaced by the hub's
version. Of any other file that differs, both versions are kept, and the hub's has the
name, even if it is the older one.

This machine then no longer knows which files you deleted or offloaded here since that
copy, so none of them is deleted elsewhere. One with a later version than the copy knows
comes back here. Delete such a file on another machine, or
[restore](/squirrel/guides/restore/#single-files-and-folders) it here by its name.

The same happens after an [offload](/squirrel/guides/offloading/) that was killed, as by a
power cut, because its index can't tell how far it got. No file is deleted elsewhere for
it. Files which you deleted here and had not synced yet stay on the other machines: name
them with [`squirrel delete`](#deleting-with-squirrel-delete). A file which you edited
here since the last sync ends as two versions.

## A database that a program has open

A program with a SQLite database open keeps its newest writes in files beside it, such
as `notes.db-wal` and `notes.db-shm`, or `notes.db-journal`. Replacing `notes.db` alone
under such a program can break the database. So a sync leaves a database alone while it
is in use: it doesn't replace, rename or remove it, or put a new file at its name. The
report of `squirrel sync` names the file and says why, and the next sync tries again.
The [agent](/squirrel/guides/agent/)'s log gives the reason only for a database that was
deleted on another machine.

- A database is in use while a program holds one of SQLite's locks on it, or while its
  `-wal` or `-journal` file has writes that the database may lack. Close the program and
  sync again. After a crash, open the database with its program once and close it.
- What a program holds in a `-wal` file reaches your other machines only once it is
  written into the database, which happens from time to time and when the program
  closes it.
- While another machine has a newer version of the database, or has deleted it, each
  sync here ends **partial**. A partial sync counts for nothing with `offload`, so files
  that are new on this machine don't count as on the hub until a sync succeeds.
- A database that a sync replaces or removes goes
  [where every replaced version goes](#where-the-replaced-version-goes).
- The files beside a database stay on their machine. A sync to a machine leaves out
  every file whose name ends in `-wal` or `-shm`, and `notes.db-journal` beside
  `notes.db`. Backups get them, `status` counts them as missing on backups alone, and
  `offload` leaves them on the disk.

Close such programs before you sync by hand, because a sync can't notice every one:

- **A program that has opened a database and hasn't used it yet** can't be noticed. A
  sync that replaces the file at that moment can break the database on this machine. The
  hub keeps the good version, as its file or, once the broken one was synced, in its
  history.
- **A program that is idle, on a database without a `-wal` file**, isn't noticed
  either. The new version takes the name, and the program's next save fails with an
  error such as `attempt to write a readonly database`.
- **A database in use on the hub** can be replaced: a sync from a laptop takes its place
  also while a program on the hub has it open.

## Deleted files

In an **archive**, a file that you delete by hand on a laptop comes back with the next
index run and sync, and no other machine loses it. Until then
[`squirrel index`](/squirrel/reference/cli/#squirrel-index) names it, as it names an
[edited one](#an-edit-in-an-archive), and
[`squirrel status`](/squirrel/reference/cli/#squirrel-status) says that there are such files. To delete it everywhere, run
[`squirrel delete`](#deleting-with-squirrel-delete) there or on the hub. A renamed or moved file loses
its old name on every machine, as in a mutable folder, because its content is still in
the folder. Squirrel tells a move by the content alone: delete one of two files with the
same content, such as two empty files, and its name goes everywhere.

In a **mutable** folder, delete a file on one laptop, in any program, and it is deleted on
your other machines too. The next index run and sync on the laptop tell the hub, which
moves its file to `.squirrel-history/run-<id>/` and keeps it there for good. Each other
machine takes its file out of the folder with its next sync, and
[removes it later](#where-the-replaced-version-goes). A renamed or moved file is deleted
at its old name and arrives at the new one. A folder that this leaves empty goes too. So
does one in which only the `.DS_Store` of a Mac is left, together with that file, on a
machine that [ignores that name](/squirrel/reference/configuration/#ignored-names).
Anything else keeps the folder, also another hidden file.

Before a machine takes a file out of the folder, the hub has to read its own copy in full
and find it good, and the machine reads its file once more. If the hub has
[no good copy](#a-damaged-copy-on-the-hub), or the file here is another version, the file
stays. The sync waits while the hub reads, which takes minutes for a large file. You can use and
index the folder meanwhile.

- **An edit is stronger than a deletion.** When one laptop edits a file that another one
  deletes, the edit stays, or comes back, on all machines.
- **Offloading isn't deleting.** [`offload`](/squirrel/guides/offloading/) frees one
  machine. The file stays on the others.
- **On the hub, delete with [`squirrel delete`](#deleting-with-squirrel-delete),** in both
  modes. A file that
  [vanishes from the hub](#a-file-that-vanishes-from-the-hub) in any other way comes back.
- **Destinations keep everything.** A deletion reaches machines in `[nodes]` and never a
  backup. The hub's next backup also gets
  [its history](/squirrel/reference/on-disk-layout/#the-history-goes-to-the-backups), so
  it has a file that was added and deleted between two backups.

### A new version of a file in an archive

An edit of an archived file is [kept beside the original](#an-edit-in-an-archive). To give
your version the name, run this on a laptop:

```sh
squirrel replace pictures "cat (edited on laptop, 29 December).jpg"
```

[`squirrel replace`](/squirrel/reference/cli/#squirrel-replace) moves the original to the
history, renames your version and syncs, which uploads the file once more. It takes
`cat.jpg` too, or a folder, and lists more than one file before `--yes` replaces them.
The original waits in `.squirrel-history` here
[like any replaced version](#where-the-replaced-version-goes), and leaves this machine only
once the hub has it. The hub keeps it for good. A laptop which had
[offloaded](/squirrel/guides/offloading/) the original has neither version on its disk
afterwards. To get the new one there, run `squirrel restore pictures cat.jpg --from hub`,
which brings the old one back, then `squirrel index pictures` and `squirrel sync pictures`,
which replace it with the new one.

A command that was killed holds nothing up: the volume's next index run or sync
[ends its run](/squirrel/concepts/runs/#runs-of-a-killed-process) and starts.

- Then run `squirrel index pictures` before `squirrel sync pictures`. In an archive the
  replacement can still be undone, after a kill right after the rename or by a sync without
  that index run: the original gets its name back, and your version lies beside it again.
  Run the command again.
- Killed between moving the original away and renaming your version, the next sync brings
  the original back, and you run the command again. In a mutable folder the original stays
  away on every machine, in the history, and your version keeps its name.
- Killed before anything moved, run the command again.

A new version from somewhere else replaces an archived file in three steps: run
`squirrel delete pictures cat.jpg`, rename the new file to `cat.jpg`, then run
`squirrel index pictures` and `squirrel sync pictures`. The hub keeps the old version in
its history.

### Bring a deleted file back

```sh
squirrel restore pictures cat.jpg --from hub
```

This works on every laptop, also on one that never had the file. The next index run and
sync bring the file to your other machines, and none deletes it again. Name a folder that
you deleted to get all of it back. A folder that still has files on the hub keeps its
deleted ones away: the report counts them, and you name each one you want. The hub's
`.squirrel-history` has the names. The
[restore guide](/squirrel/guides/restore/#deleted-files-from-a-machine) has the rest.

### Deleting with squirrel delete

```sh
squirrel delete pictures cat.jpg 2019/holiday
```

[`squirrel delete`](/squirrel/reference/cli/#squirrel-delete) moves the files to the
hub's history, and every other machine removes its copy with its next sync, as for a
deletion made on a laptop. `--dry-run` lists them first. Run on the hub, the command
says how to get a file back: copy it from the history to its old place and index the
folder.

On a laptop the command asks the hub to delete the files, and then syncs, which
removes them there. It asks only for files that the laptop has indexed, and the hub
deletes those which it has with the same content. As for a `squirrel delete` there,
the hub has to have indexed the folder.

### A file that vanishes from the hub

The hub is where the other machines get their files from, so a file that disappears
there, as after `rm`, a slip in a file manager or a damaged disk, counts as lost. The
next index run on the hub says so, and the next sync of a machine that has the file
brings it back. Until that index run, nothing notices. An old version that
disappears from `.squirrel-history` counts as lost too, and no sync brings it back.

`index` prints a warning, the [agent](/squirrel/guides/agent/) logs it as
`index.files_lost`, and [`status`](/squirrel/reference/cli/#squirrel-status) and the
[TUI](/squirrel/guides/tui/) show it in red with the first file and the number. The
warning stays when the files are back, so that you still hear of it. Once you have
seen it, end it with `squirrel verify clear-alarm <name of the hub>`. Later losses add
to the number until you do.

A file that you renamed or moved on the hub is no loss, as its content is still in the
folder, so nothing warns. The next sync of a machine that has it brings the old name
back all the same: to rename a file everywhere, rename it on a laptop. Every machine
that receives syncs behaves like the hub here.

### Many deletions wait for you

In an archive none wait: no vanished file is deleted elsewhere there.

A disk that isn't there looks like many deleted files. So these deletions wait, while
everything else syncs:

- more than 20 files that are also more than one in ten of the files the two machines
  share, or
- more than 20 files of one folder that is still there and has nothing left in it.

The report of the sync says so, and [`status`](/squirrel/reference/cli/#squirrel-status)
is amber. Put the files back, or confirm:

```sh
squirrel sync pictures --confirm-deletions
```

A whole folder that is missing or empty is [no deletion](/squirrel/guides/restore/#a-missing-or-empty-folder):
Squirrel refuses to index it.

### A damaged copy on the hub

When the hub's copy of a deleted file is damaged or can't be read, each machine that still
has the file keeps it. The report says that it `stays here`, and why. All other files
sync, but the run ends **partial**, as the hub has no good copy of a file that is here. So
[`offload`](/squirrel/guides/offloading/) frees no file that is new since the last
successful sync. The next sync tries again.

To end this, run a full index on the hub:

```sh
squirrel index pictures
```

If the copy is damaged, the hub no longer counts the file as deleted. The next sync of a
machine that kept it sends it to the hub, and it comes back on every machine. Delete it
once more if you don't want it: the hub's history then has a good copy. The damaged one
stays in the history too.

If the hub can't read the copy, the index run says so and changes nothing. Make the file
readable, and the next sync removes the file here.

### What to know

- In an archive, the files of a card or disk mounted inside the folder that is away
  count as vanished, and the sync downloads them into its mount folder. The card hides
  them again when it is back. Keep such a card outside the folder.
- A card or disk mounted inside the folder, with 20 files or fewer, counts as deleted when
  it is away. So does a larger one with fewer than a tenth of the files whose mount folder
  is gone too. The other machines remove those files, and the hub's history keeps them.
  They come back when the card does and the folder is indexed and synced.
- If you add a file with the same name and content on a machine that hasn't heard of the
  deletion yet, it is removed there too. The hub's history has it.
- A folder that became a file stays a folder on the other machines until you move it away
  there.

## How the bytes travel

A peer sync is one conversation over one connection. The initiator opens a
session against the peer's `endpoint`, negotiates a per-path plan, streams
each content object it owes straight to that same endpoint, and asks the
receiver to verify and commit. Bearer token, TLS, and the optional
certificate pin cover the transfer exactly as they cover the plan — there is
no second address to configure and no second trust anchor to get right.

Two properties fall out of keying the transfer by content hash rather than
by path:

- **Duplicate files cross the wire once.** Several paths wanting the same
  BLAKE3 in one run are satisfied by a single upload, which the receiver
  fans out locally.
- **The receiver is the authority on what landed.** It hashes the stream as
  it writes and refuses anything that does not match the digest it was
  addressed to, so a file edited between indexing and sending is rejected
  rather than stored under the wrong hash. The verify phase then re-reads
  what is on disk, and only a clean verify advances durability.

A sync to a machine sends a file only when this disk holds it as indexed: with
the indexed size and time, or starting with the indexed content, which for a
file indexed as empty means still empty. A file that is missing or changed, after
a lost disk, an older index or an interrupted restore, is left out before
anything is sent, so the receiver keeps what it holds. The
run ends **partial** and names it, except for a file that is gone from the disk
and whose indexed version the last successful sync to that machine carried: a
warning counts those and names a few, and the run can end as a success. After
a whole-computer restore or `db restore`, this exception waits for the next successful sync.
Run `squirrel index <folder>` when you changed or deleted a file on purpose (on a
machine that others sync to, delete with `squirrel delete`), and
`squirrel restore <folder> --from <machine> --in-place` when it should be there,
with its path after it to bring back that file alone. In a folder whose
[restore is unfinished](/squirrel/guides/restore/#a-restore-that-didnt-finish),
the warning names the command that finishes it, and no deletion is sent.
A folder without its `.squirrel-volume` marker, or with another folder's, is
refused before the run begins.

A problem with one file costs only that file. If it changes while the sync runs,
or the receiver cannot take its bytes, the run ends **partial**: it names the
path and why, and commits everything else. A receiver-side failure is retried
within the run; a local file that changed waits for the next index. The run
gives up on the peer as a whole only when the peer itself is unwell — several
uploads in a row failing, or one it stops taking for ten minutes, as a hung
disk behind a live agent would. Either way the receiver keeps every upload it
verified on the way in, so the next run picks up where this one stopped rather
than starting over.

Both ends must speak the same version of the peer-sync protocol. A node that speaks
another is refused, so install the same version of squirrel on all machines.

## A new address, or a new machine

When a machine gets a new address, change `endpoint` in its `[nodes.<name>]`
block. The next sync goes there, and nothing else needs doing. The token and the
certificate pin in the block are checked on every connection, as before.

Squirrel tells machines apart by their names. When a different machine takes over
a name, such as a reinstalled NAS with an empty index, put its `endpoint`, token
and certificate pin in the same block:

- The next sync sends it every file this machine holds that it lacks.
- [`offload`](/squirrel/guides/offloading/) asks a machine which files it has
  right before it frees them, so it frees only what the new machine holds. With
  `--dangerously-trust-last-sync` it asks no machine, and can free a file that
  only the old one had.
- Until that first sync, [`status`](/squirrel/reference/cli/#squirrel-status)
  still shows what the old machine got, as caught up and durable.
- A file that `offload` removed earlier is no longer on this machine, so no sync
  sends it. [`squirrel verify <name>`](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file)
  names each one offloaded on that name's word that the new machine lacks, and
  `status` turns red. Copy such files from the old machine, or from another
  destination, before you give the old one up.

## When a sync stops halfway

The receiving machine holds a volume for one sync at a time and refuses a second
one meanwhile. A sender can go away in the middle: the laptop's lid closes, the
network drops, the process is killed.

When that sender starts a new sync of the volume, the receiving agent ends the
old one at once and goes on with the new one. While a call of the old sync is
still being worked on, the new one is refused instead. A new sync from another
sender never ends it. Without a new sync, the agent ends the old one after an
hour without a call.

Either way the run on the receiver is recorded `failed` with the reason, and the
volume is free. A sender that returns to an ended sync is refused and records its
own run as `failed`.

At its end a sync asks the receiver what it holds, and the sender records that as the
version both last had. So an edit that arrived counts as sent, also where the answer to
its upload got lost, and turning the edit back is a new edit. Where the connection stays
down until the sync gives up, that question gets no answer. Turn such an edit back before
the next sync, and it looks like an old copy: the sync replaces it with the version that
arrived, and moves your file to `.squirrel-history/run-<id>/` in your folder.

A push from the receiver to a destination records less evidence while a sync to
the receiver is unfinished: still open, or ended `partial`, `failed` or
`aborted`. It leaves out the files which that sync brought new to the folder, and
every file which their machine first indexed in the same run or a later one, also
the ones it sends. `status` on either machine counts them as missing there until
a later sync of that sender ends `success` and the receiver pushes again. So a
path which keeps every sync `partial`, such as one
[the receiver cannot write](#a-path-the-receiver-cannot-write), keeps the newer files
counted as missing.

A sender which never comes back under its name, such as a machine set up again
under a new one after a dropped sync, leaves the files which had arrived counted
as missing at the destinations, although the pushes send them. `offload` on the
receiver keeps them, also after you move them there. This ends once a sync from
the old index, if you still have it, ends `success`. In a chain of machines, the
next one does not hear that a sync to the one before it is unfinished, so files
sent on from there meanwhile can make the next machine's destinations look
complete too early.

The receiver lists each file in its index as it puts it in place, so the files
that arrived stay, and stay listed, also when the receiving agent was killed;
only the one file which was being put in place then can be missing from the
index. The sender may edit one of them before it syncs again: in a mutable folder that
edit replaces the version that arrived, and in an archive both are kept.

Where a sync replaces a file, the receiver stops listing the old version in its
index before it moves it to `.squirrel-history/run-<id>/`, and then lists it
there. A sync that stops
before the new version arrives therefore leaves no record of a file that is
gone, and the next sync sends the file, in whichever version the sender holds by
then.

A sync that is killed while it replaces a file here leaves the old version in
`.squirrel-history/run-<id>/`, and the next sync brings the new one if it isn't there.

A slow sync carries on. A call the receiver is working on keeps the sync open
however long it takes, and so does an upload that is still receiving bytes. An
upload that receives none for an hour is broken off, so a sender that hangs with
its connection open can hold the volume for two hours.

To free the volume sooner, run
[`squirrel runs fail <id>`](/squirrel/reference/cli/#squirrel-runs-fail) on the
receiving machine with the id of its running sync. The agent ends the session
within a minute, once no call of the sender is in progress.

On the sender, the run of a killed `squirrel sync` reads
[`aborted`](/squirrel/concepts/runs/#runs-of-a-killed-process) and holds nothing
up: the next sync of the folder from there just starts.

## What the other machine holds

This machine asks a node what its destinations hold for a folder, after each sync
to that node. This is how [`squirrel status`](/squirrel/reference/cli/#squirrel-status)
shows what a destination only the other machine pushes to holds. It frees
nothing: [offload](/squirrel/guides/offloading/#only-this-machines-own-proof-counts)
counts what this machine recorded itself.

Give it [its own cadence](/squirrel/guides/agent/) with `pull_durability_every`
rather than relying on syncs. A receive-only node never initiates a sync, and any
node stops asking when nothing changes.

The answer covers every destination the node reports except one that has this
machine's own name. A component this machine recorded itself stays as it is,
whatever the node reports, and for a target this machine has a completed
whole-volume sync to, no vector component is taken at all. A component is never
lowered either: where the node reports less than it did before, the recorded one
stays and the agent's run reads `partial`. What is recorded carries the node's
own verification instant, capped at now, so `status` shows no fresher evidence
than the node holds.

## A file and a folder of the same name

Where a file on the sender has taken the place of a folder, or a folder that of a
file, the receiver moves what stands there to `.squirrel-history/run-<id>/` before it
writes, and removes the folders left empty. Two things stay as they are:

- **A folder with files of the receiver or of another machine.** The sender's file gets
  a name of its own beside it, as in a
  [conflict](#the-same-file-edited-on-two-machines). That counts files an index run has
  listed; one saved there since moves to the history.
- **Whatever took the place of an old copy.** The sender's file is
  [behind](#an-old-copy-never-replaces-a-newer-version).

A symlink or a special file in the way stays, as does a folder which still holds
one. That one path [cannot be written](#a-path-the-receiver-cannot-write).

The other machines follow when a file became a folder. A folder that became a file stays
there until you move it away.

## A path the receiver cannot write

A path the receiver cannot write, such as one in a folder it has no permission
for, fails alone: the run ends `partial` and names it with the reason, and the
other files are delivered. A file which could not be moved aside stays where it
is and stays listed. A deletion which the receiver can't carry out there doesn't make
the run `partial`: the report says `not deleted`, and the next sync asks again.

Right before the receiver puts a file in place, it looks at what stands there. A
file with other content was saved on the receiver during the sync. It is listed and
stays, and the sender's upload is refused: `another file was saved here meanwhile, and it
stays`. The next sync keeps both versions, or brings the receiver's edit. A file saved on
the receiver in the instant between Squirrel's last look and its rename is
overwritten; when the receiving agent hangs in that instant, it lasts as long as
the hang.
