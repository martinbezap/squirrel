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

Peer sync brings the new files of another squirrel node here, and sends it this
machine's files. That node counts for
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

## New files come here first

Each `squirrel sync` to a node begins with a **fetch**: every file the node holds
at a path this machine never listed is copied into the folder. Then the push sends
what this machine has. So machines that sync a folder with the same hub all get
each other's new files: a laptop adds `cat.jpg`, a desktop adds `dog.jpg`, and
once each has synced and the first has synced again, both have both.

- The folder fills up with everything the hub has for it, so it needs room for
  all of that. A full disk ends the fetch, and the push goes on.
- **Only new files travel this way.** An edit on one machine reaches the hub at
  most, and a deletion not even that. So edit a file on the machine it came from: an
  edit made elsewhere becomes a [conflict](#conflicts-and-the-contested-freeze) on the
  hub. A file which this machine's index has listed, and which you
  deleted, renamed or offloaded since, doesn't come back at its old name. A file
  which another machine sent and later deleted is still on the hub, so it arrives
  here as a new one.
- A fetched file is like one you copied in by hand. Once the push has ended, the sync
  indexes the folder, as `squirrel index --shallow` does, and lists the new files. The
  next push covers them, and only then can [`offload`](/squirrel/guides/offloading/)
  free them. Where that index run fails, the report says `not listed yet` and why. A
  fetched file that you delete before it is listed comes back with the next sync. The
  same goes for a sync that is killed before it lists its files.
- A file named `.DS_Store`, in which a Mac keeps how it shows a folder, is not fetched.
- The fetch replaces and removes nothing. Where the name is taken, also in other
  upper and lower case, or a link or a file stands where a folder is needed, the
  hub's file stays there and the report says so as `left on <node>`. So does a file
  whose content this machine offloaded under another name.
- Every file is checked against its hash before it gets its name. One that fails is
  reported as `not fetched`, the run ends **partial**, the push goes on, and the
  next sync tries again.
- You can index the folder while a fetch runs. A fetch waits up to five minutes for an
  index run or a received sync to end. After that, and at once where an offload, a
  restore or another fetch works on the folder, it stops with a line that says so, the
  push goes on, and the next sync fetches the rest.

A fetch reads the node's index, so a file saved there by hand comes after an index
run there. The [agent](/squirrel/guides/agent/) logs how many files a sync `fetched`,
and why one ended partial as `scheduler.incomplete`.

### An old copy never replaces a newer version

When another machine edited a file and this one still has the version from before,
its push leaves the hub's file alone. The report names the file as `behind`, and the
run ends **partial** on both machines. It does so at every sync until the two are the
same again. Look at both versions first. To take the hub's, move yours out of the
folder, copy the hub's in its place, run `squirrel index <folder>` and sync.
Until then the hub counts what this machine sends as an
[unfinished sync](#when-a-sync-stops-halfway), and `offload` frees nothing here that
is newer than the last successful sync.

The hub knows an old copy by its content: it had exactly these bytes at that path and
has listed others there since. The same holds where a folder has taken the place of the
file, or a file that of a folder above it. If yours is the right one, move what the hub
has there out of its folder, run `squirrel index <folder>` there, and sync again.

- **Other bytes with the same size and modification time are damage**, because an edit
  changes one of the two. Your good file then gets the name again, and the hub keeps the
  damaged one as a [conflict](#conflicts-and-the-contested-freeze). A file that was cut
  short counts as an edit, also with its old time.
- A machine which turns back a file that it sent itself replaces it, as with any edit.
  While its syncs end partial, for example over another old copy, the hub can't tell
  that from an old copy and answers `behind`.

A hub whose index was built anew no longer knows its earlier versions. There an old
copy becomes a [conflict](#conflicts-and-the-contested-freeze): it gets the name, and the
newer version is kept in `.squirrel-conflicts/`.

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
Run `squirrel index <folder>` when you changed or deleted a file on purpose, and
`squirrel restore <folder> --from <machine> --in-place` when it should be there,
with its path after it to bring back that file alone.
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

Both ends must speak the same peer-sync protocol, which is v5. A node that speaks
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

A push from the receiver to a destination records less evidence while a sync to
the receiver is unfinished: still open, or ended `partial`, `failed` or
`aborted`. It leaves out the files which that sync brought new to the folder, and
every file which their machine first indexed in the same run or a later one, also
the ones it sends. `status` on either machine counts them as missing there until
a later sync of that sender ends `success` and the receiver pushes again. So a
path which keeps every sync `partial`, such as an unresolved conflict or
[an old copy](#an-old-copy-never-replaces-a-newer-version), keeps the newer files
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
index. The sender may edit one of them before it syncs again. The
receiver takes that edit as an ordinary replacement, and keeps the version in
between in its history, when this sender put that version there, it is unchanged
since, and the new content was first written after it, on the same machine. The
same goes for the files of a sync which ended `partial`. Otherwise the edit is a
[conflict](#conflicts-and-the-contested-freeze):

- the file was edited on the receiver, or removed and brought back there;
- another machine put that version there;
- the new content was first written on another machine, or before the version
  that arrived, as after an undo, a copy of an older file, or a restore of the
  sender from a backup.

Where the content is one that the receiver had at that path before, it is an
[old copy](#an-old-copy-never-replaces-a-newer-version) instead, and the receiver
keeps its file.

One exception is a version which the sender had sent earlier, put back on the
receiver: once an index run there has recorded it, or when it is put back before
a dropped sync has been ended, the sender's next version replaces it, and it
stays in the history.

Another is an edit which the receiver recorded as it ended a dropped sync. When
the sender deletes the file, syncs, and creates it again, the new file replaces
that edit without a conflict; the edit stays in the history.

A sender whose files and index went back in time, after
[`restore --whole-computer`](/squirrel/guides/disasters/) or
[`db restore`](/squirrel/reference/cli/#squirrel-db-restore), replaces newer
versions on the receiver with its older ones at its next sync. The newer
versions stay in the receiver's history. To keep them, first run
`squirrel restore <folder> --from <machine> --in-place` on the sender, then
`squirrel index <folder>`. An index copy taken before the folder's first sync to
that machine takes none of them; the restore names them, and you copy them from
the receiver's disk.

Where a sync replaces a file, the receiver stops listing the old version in its
index before it moves it to `.squirrel-history/run-<id>/`, and then lists it
there. A sync that stops
before the new version arrives therefore leaves no record of a file that is
gone, and the next sync sends the file, in whichever version the sender holds by
then. Where the new version conflicts with the old one, the receiver
[freezes the path](#conflicts-and-the-contested-freeze) before it moves
anything, so a sync that stops there leaves a conflict for you to resolve.
`squirrel conflicts` names where the old version is preserved once the receiver
has recorded it there. Until then the column shows `—`, and
[`squirrel query <file> --history`](/squirrel/reference/cli/#squirrel-query) on
the receiver lists the versions the path has had. It stays that way when a sync
was killed after the move and before the record; the file is then under
`.squirrel-conflicts/`.

A slow sync carries on. A call the receiver is working on keeps the sync open
however long it takes, and so does an upload that is still receiving bytes. An
upload that receives none for an hour is broken off, so a sender that hangs with
its connection open can hold the volume for two hours.

To free the volume sooner, run
[`squirrel runs fail <id>`](/squirrel/reference/cli/#squirrel-runs-fail) on the
receiving machine with the id of its running sync. The agent ends the session
within a minute, once no call of the sender is in progress. A sender which is
still sending then can leave a file that was edited on the receiver frozen
without a copy in `.squirrel-conflicts/`; the next sync moves the edit to
`.squirrel-history/`.

A `squirrel sync` that was killed also leaves its run `running` on the sender,
which refuses a new sync until that run is ended: by the sender's agent at its
next start, or by `squirrel runs fail` there.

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
file, the receiver moves what stands there aside before it writes. A file which
this sender delivered in a finished sync, unchanged since, goes to
`.squirrel-history/run-<id>/`, as does a file the receiver's index does not list.
A file edited or written on the receiver, or sent by another machine, is kept
under `.squirrel-conflicts/` and freezes its path. The sender's run reports
nothing of that; `squirrel conflicts` on the receiver does. Folders left empty
are removed.

A symlink or a special file in the way stays, as does a folder which still holds
one. That one path [cannot be written](#a-path-the-receiver-cannot-write).

## A path the receiver cannot write

A path the receiver cannot write, such as one in a folder it has no permission
for, fails alone: the run ends `partial` and names it with the reason, and the
other files are delivered. A file which could not be moved aside stays where it
is and stays listed. Where that file was edited on the receiver, its path is
already [frozen](#conflicts-and-the-contested-freeze) as a conflict, and
`squirrel conflicts` shows no preserved copy until a sync can move the edit
aside.

## Conflicts and the contested freeze

When the same path is edited on two machines between cadences, when two machines each
add a file under the same name, or when a file is edited on another machine than the
one that sent it, both versions are
legitimate and squirrel refuses to lose either. The receiver keeps one version
live and preserves the other under `<volume>/.squirrel-conflicts/run-<id>/`.
Syncs from there to destinations leave out that folder and `.squirrel-history/`:
what is in them stays on that machine.

That alone would let the two machines re-assert their versions at each other
forever, one conflict copy per tick. So the first conflict also raises a
**contested freeze** on the path: while it stands, a divergent re-assertion from
any peer is refused rather than applied, and the flip-flopping stops at the first
conflict, preserved once.

A sync that carries a refused path ends **partial** on the sending machine, so
`squirrel sync` exits non-zero and `status` shows the target amber. The other
files are delivered, but the run records nothing for
[`offload`](/squirrel/guides/offloading/): files added or changed since the last
successful sync stay on disk until you resolve the conflict on the receiving
machine and sync once more.

```sh
squirrel conflicts                              # what is frozen
squirrel conflicts resolve <volume> <path>      # unfreeze it
```

The freeze is not just the hub's business — each node mirrors it into its own
index, so the losing edge machine sees a contested badge on its own dashboard
instead of green 0-file syncs while its local file quietly differs from the
hub's copy. Conflict and contested counts also land on the initiators' run
rows. The sending machine keeps its own freeze after you resolved on the
receiving one, so resolve the path there too.

Resolving **clears the latch; it does not pick a winner.** The version that is
live stays live. Adopting the preserved copy instead is a deliberate
[`restore`](/squirrel/guides/restore/) — never something `resolve` does silently.
Squirrel never resolves a conflict on its own; the latch exists precisely because
that call is yours.

### An edit on the receiver during a sync

Right before the receiver puts a file in place, it looks at what stands there. A
file with other content than the sender's was written on the receiver during the
sync: an edit of a file which had already arrived, which the sender is asked to
send again, or a file saved there before its upload came. The receiver keeps it
as a conflict, and the sender's version is live.

The sender's run succeeds and reports nothing of it. `squirrel conflicts` on the
receiver names the path and the preserved copy, and the sender hears of the
freeze once a later version of the path is refused. Where the run already holds
a copy of the path, each further one is kept beside it, as `<path>~2`,
`<path>~3` and so on; `squirrel conflicts` names the first. A file saved on the
receiver in the instant between Squirrel's last look and its rename is
overwritten; when the receiving agent hangs in that instant, it lasts as long as
the hang.

In a folder which lies on another disk than the volume, the receiver cannot move
the edited file to `.squirrel-conflicts/`. The file stays where it is. The sync
during which it was edited ends `partial`, and so do the sender's later ones,
until someone moves the file away and resolves a freeze on the path.
