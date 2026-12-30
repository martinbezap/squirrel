# Sync in both directions

Status: design, not built. This document is what the build follows.

Several machines edit the same folder and sync through a hub. Each machine gets
every file, every edit and every deletion. No version is lost. `offload` stays
exactly as strict as it is today.

It is written against the code after the removal of the desktop app, hooks,
Kopia destinations, `squirrel audit`, `peer-sync history`,
`peer-sync pull-durability`, `dedup_strategy` and the packed format without
encryption, and after `squirrel restore --whole-computer` replaced
`squirrel recover`. All machines update together, so one protocol version is
enough. The index migrates forward only.

Every claim about today's code names the function it was read in. Section 11
lists what was tried with the real program. A *folder* here is what the code
and the commands call a volume.

## 1. The design in short

A sync is always started by one machine toward another. This document calls the
machine that starts it the **laptop** and the machine it syncs to the **hub**.
The hub's own sync to a machine that only receives is the same pair with the
hub in the laptop's place.

1. A sync does two things in a row: it **fetches** what the hub has, then it
   **pushes** as today. The laptop makes every request, so the hub never has to
   reach it.
2. The hub decides the order of versions. It keeps every version it replaces
   and every file that is deleted, in `.squirrel-history`, as it does today
   (`moveToHistory`).
3. The laptop remembers, per hub and path, the version both last had: the
   **agreed version**. It sends it with every file. That tells an edit from an
   old copy, and it is the only new memory edits need.
4. A deletion is a file that is gone from a working machine and that both had
   agreed on. The hub moves its copy to history and marks the path deleted. The
   other machines remove their copy only after the hub answers that it still
   has those exact bytes.
5. When two machines edit the same file, the first to reach the hub keeps the
   name. The second lands beside it under a name that says who edited it.
6. Fetching writes files and nothing that `offload` reads. A fetched file is,
   for the index, a file that appeared in the folder.

## 2. What machines remember and tell each other

### 2.1 What the index already knows, and uses

| Need | Existing source |
| --- | --- |
| What is at a path now | the live row of `files` (`present`, `missing`, `offloaded`) |
| That a file vanished from the disk | `missing`, set by `store.MarkMissing` after a clean scan (`index.finalizeMissing`) |
| Earlier versions of a path on the hub | the `superseded` rows of that path and the files in `.squirrel-history` |
| Which folders differ | the folder hashes of the walk (`store.ComputeShallowHash`, `folderDigest`, `processWalkResponse`) |
| The bytes of any content the hub has, history included | `POST /v1/sync/fetch` (`openContent` reads `store.ListPresentByContent`, which covers reserved folders) |
| Whether the hub has a file, or its content elsewhere | `POST /v1/sync/held` (`heldElsewhere` answers "at another path of the volume") |
| That a machine receives syncs from others | `store.ListInboundRuns` |

### 2.2 New table `agreed_files` (step 2)

```sql
CREATE TABLE agreed_files (
    peer_node_id INTEGER NOT NULL REFERENCES nodes(id),
    volume_id    INTEGER NOT NULL REFERENCES volumes(id),
    path         TEXT    NOT NULL,
    blake3       BLOB    NOT NULL CHECK (length(blake3) = 32),
    deleted      INTEGER NOT NULL CHECK (deleted IN (0, 1)),
    run_id       INTEGER NOT NULL REFERENCES runs(id),
    PRIMARY KEY (peer_node_id, volume_id, path)
) STRICT, WITHOUT ROWID;
```

One row says: this machine and that peer last had `blake3` at `path`, or, with
`deleted = 1`, agreed that the path is deleted and had that content. `run_id`
is the local sync run that wrote the row. Only the laptop of a pair writes it.
The hub keeps nothing per laptop.

Why nothing existing serves. A `files` row keeps the run it was first seen in
and the run of its last status change. A path that went A, B, A, B has two
rows, and no row says which one was live at the last sync. A push that ended
`partial` leaves no mark per file. Without the agreed version the hub cannot
tell "this machine edited the file" from "this machine has an old copy", and
would have to choose between replacing a newer version and making a conflict
of every old copy.

The path is text and the content is a hash, so a row can be written for a file
that the index has not listed yet.

### 2.3 New table `deleted_paths` (step 3)

```sql
CREATE TABLE deleted_paths (
    volume_id INTEGER NOT NULL REFERENCES volumes(id),
    path      TEXT    NOT NULL,
    blake3    BLOB    NOT NULL CHECK (length(blake3) = 32),
    run_id    INTEGER NOT NULL REFERENCES runs(id),
    PRIMARY KEY (volume_id, path)
) STRICT, WITHOUT ROWID;
```

One row says: the file at `path` was deleted on purpose, and it had this
content. It exists on every machine. A row is written in the same transaction
that takes the path's live row away (`store.SupersedeLivePath`). It is removed
in the same transaction that makes a row live at the path again
(`store.Upsert`, `store.RecordArrival`). The run and the history rows keep the
record of the deletion.

Why nothing existing serves. `missing` means "this machine's scan found the
file gone". On the hub that is a loss that the next sync repairs, and it must
not spread. A path whose only rows are `superseded` looks the same after a
deletion and after a replacement whose upload failed. A new value of
`files.status` would do the same work, but it needs a rebuild of `files` and a
review of every query that reads a status. The table touches no existing
query.

The hub treats a path as deleted only while it still has the deleted content
somewhere in the folder (`store.ListPresentByContent`). If its history copy is
gone, the path counts as never known, and the file comes back from the next
machine that has it.

### 2.4 One new column: `nodes.index_epoch` (step 2)

`ALTER TABLE nodes ADD COLUMN index_epoch INTEGER`. The laptop stores the last
epoch each hub reported. The hub computes its epoch from rows it has: the start
time of the newest run that `store.PrepareSnapshotInstall` recorded, or else of
its first run. When the reported epoch differs from the stored one, the laptop
deletes its `agreed_files` rows for that hub before it does anything else.

This is the guard against a hub whose index was installed from an older copy
or made anew. Without it the laptop would believe old agreements, and a hub
that went back in time would take every machine back with it.

`store.PrepareSnapshotInstall` also deletes every `agreed_files` row of the
index it installs. That is the same guard for the laptop's own index.

### 2.5 Messages

One protocol number, raised by each step that changes a message. The hub
answers a `begin`, or a `/v1/sync/files` request with `folders`, that carries
another number with an error, so machines on different versions change
nothing. `negotiateProtocol`, the flat plan and versions 1 to 4 go away in
step 2.

| Message | Field | Step | Meaning |
| --- | --- | --- | --- |
| `FilesRequest` | `protocol_version` | 1 | See above. |
| `FilesRequest` | `folders: [{path, known}]` | 1 | Folders to describe. `known` is the asker's own hash of the folder. Absent: the whole folder tree, as `restore` asks today. |
| `FilesResponse` | `folders: [FolderDigest]` | 1 | One per asked folder: both hashes and the child folders, as the walk returns them. `files` then holds the present files directly in the asked folders whose hash differs from `known`. |
| `FilesResponse` | `index_epoch` | 2 | See 2.4. |
| `FilesResponse` | `deleted: [{path, blake3}]` | 3 | The `deleted_paths` rows of the asked folders. |
| `IndexEntry` | `agreed` (hex, empty when none), `agreed_deleted` (bool) | 2 | The laptop's `agreed_files` row for the path. |
| `PlanRequest` | `deletions: [{path, blake3}]` | 3 | Deletions the laptop proposes or passes on. |
| `PlanResponse` | dispositions `behind`, `deleted`; `conflict` with `kept_as`; per deletion `deleted` or `kept` | 2, 3 | See section 3. `contested` goes away. |

`known` is `store.ComputeShallowHash` over the laptop's present and offloaded
files of the folder. The hub's hash covers its present files. So a folder whose
files the laptop has offloaded is compared at every sync, but its files are
listed only when the hub has something else.

## 3. One path, every case

`X` is the content the hub has at the path. `Y` is the content the laptop
sends. `A` is the agreed version. `W` is the content of a deletion.

### 3.1 The hub receives an entry or a deletion

| The hub has ↓ | same content (`Y = X`) | new file (nothing agreed) | edit (`Y ≠ A`) | unchanged (`Y = A`) | deletion of `W` |
| --- | --- | --- | --- | --- | --- |
| present, still the agreed version (`X = A`) | — | — | **replace**: `X` to history, `Y` takes the name | already correct | `W = X`: answer `deleted`, file to history, path marked deleted |
| present, another version (`X ≠ A`, or nothing agreed) | already correct | **behind** if `Y` was at this path here before, else **conflict** | **behind** if `Y` was at this path here before, else **conflict** | **behind** | `W = X`: as above. `W ≠ X`: answer `kept`, the edit wins |
| missing, offloaded, tombstoned or lost | — | take `Y` | take `Y` | take `Y` | `kept` |
| deleted on purpose with content `W'` | — | `Y = W'`: answer `deleted`, take nothing. Else take `Y` | `Y = W'` without `agreed_deleted`: answer `deleted`. Else take `Y` | `Y = W'` without `agreed_deleted`: answer `deleted`. With it: take `Y` | `deleted` |
| never known | — | take `Y` | take `Y` | take `Y` | `kept` |

- **Behind**: nothing changes on the hub. The laptop records `Y` as agreed, and
  its next fetch replaces the file.
- **Conflict**: `X` keeps the name and `Y` lands at the conflict name
  (section 5).
- "`Y` was at this path here before" is a `superseded` row with that path and
  content. It makes an old copy a `behind`, not a conflict.
- `agreed_deleted` on a file means: this machine knew the path was deleted and
  the file is there again. That is a file put back on purpose. The same content
  without the flag is a copy on a machine that missed the deletion.
- "Take" for a `missing` or `offloaded` row is today's code unchanged
  (`classifyMissingPath`). Taking a file at a path marked deleted clears the
  mark.

### 3.2 The laptop reads the hub's list (the fetch)

`C` is the laptop's content at the path. `A` counts only while the agreement is
not marked deleted.

| The laptop has ↓ | hub lists the same content (`X = C`) | hub lists a new file or an edit (`X ≠ C`) | hub lists the path as deleted with `W` |
| --- | --- | --- | --- |
| no live row, no mark, no file on disk | — | **take** `X` | nothing |
| a file on disk that the index has not listed | record the agreement | leave and report | leave |
| present, unchanged (`C = A`) | agreed | **replace** `C` by `X` (3.3) | `W = C`: **remove** (3.4). Else leave |
| present, other: edited, never agreed, or the path is agreed as deleted | record the agreement | leave. The push decides (3.1) | `W = C` and the path is agreed as deleted: leave, the push puts it back. `W = C` otherwise: **remove**. `W ≠ C`: leave, the edit wins |
| missing, agreed `A` | `X = A`: leave, the push proposes the deletion. A keeper takes `X` (4.1) | `X ≠ A`: **take** `X`, an edit wins over a deletion | `W = C`: record the deletion |
| missing, never agreed | leave | leave | `W = C`: record the deletion |
| deleted on purpose with `W'` | `X = W'` and agreed as deleted: **take**, it was put back elsewhere. `X = W'` and no agreement: stay deleted, the push proposes it again | `X ≠ W'`: **take** `X` | nothing |
| offloaded, tombstoned or lost | record the agreement | leave. It stays offloaded with its version | leave |

Whenever the fetch puts a file at a path, one transaction takes the path's
live row out (`store.SupersedeLivePath`), removes its `deleted_paths` row and
records `X` as agreed. The next scan lists the file as one that appeared. The
fetch writes no present row. Without that rule a `missing` row and a fresh
agreement would read as a deletion of the file that just arrived.

Step 1 uses only the first row, and narrower: it takes a file only where this
machine has no row of any status at the path and no file on disk.

A sync never changes an offloaded row. When the file is restored later, it is
a present file and the rows above apply.

The fetch takes files before it replaces or removes any. A folder that moved
on another machine is then copied on the laptop's disk from the old paths
(`store.GetPresentByBlake3InVolume`), not downloaded.

### 3.3 Replacing a file on the laptop

1. Hash the file. If it is no longer `A`, stop: the index is behind an edit.
2. Fetch `X` to a staging file and check its hash (`restorePlacer`).
3. Rename the old file to `.squirrel-history/run-<n>/<path>`.
4. Place `X` at the path without replacing (`renameNoReplace`).
5. Record, as in the rule above.
6. Hash the history copy. If it is `A`, and the hub answers `/v1/sync/held`
   with held or "at another path" for `A`, unlink it and remove the folders
   that step 3 made. Otherwise it stays in history, the next scan lists it,
   and the sync reports it.

`<n>` is the laptop's own sync run, which begins before the fetch.

### 3.4 Removing a deleted file on the laptop

1. The hub must answer `/v1/sync/held` with held or "at another path" for
   `W`. If it does not, the file stays and the sync reports it.
2. Rename the file to `.squirrel-history/run-<n>/<path>`.
3. Hash the history copy. If it is `W`, unlink it. Otherwise it stays in
   history and the sync reports it.
4. In one transaction: take the row out, write `deleted_paths`, record the
   agreement as deleted.

The file leaves its path before the index says so. A cut between the two
leaves a row that says present for a file that is gone. The next scan marks it
`missing`, the push proposes the deletion, and the hub answers `deleted`.
`offload` records first and unlinks second, because there a row that says
present for a missing file would read as a deletion.

The file is hashed after it left its path, so a program that saves to the path
in that moment loses nothing.

### 3.5 After the push

- For every entry answered already correct, replaced, or taken and verified,
  the laptop records `Y` as agreed. Already correct is recorded when the plan
  answer arrives.
- `conflict`: after the upload is verified, the laptop renames its own file to
  `kept_as`, takes the old row out, deletes the agreement of the path and
  records `Y` as agreed at `kept_as`. The next fetch takes the hub's version
  as a new file. If the name is taken on the
  laptop, the file stays and the next sync repeats the answer.
- Deletion answered `deleted`: the laptop takes the `missing` row out, writes
  `deleted_paths` and records the agreement as deleted. `kept` changes
  nothing.
- When the laptop has no agreement with this hub for the folder, the plan
  carries every folder, not only the ones that differ. That is the first sync
  after the update, after a new setup, and after the epoch changed. It writes
  the agreements for every file both already have.

A push ends `success` exactly as today: only when the hub has every present
file of the laptop at its path. An answer `behind`, `conflict` or `deleted`
for an entry makes the run `partial`. The next sync ends `success`.

## 4. Deletions

### 4.1 What counts as a deletion

A laptop proposes a deletion for a path when all of this holds:

- the live row is `missing`,
- no file is at the path now,
- the path is agreed with this hub as present,
- no other machine has ever delivered files of the folder to this machine
  (`store.ListInboundRuns` is empty for every peer).

It sends the agreed content as `W`.

A machine also passes on a `deleted_paths` row, with its content as `W`, when
the path is still agreed as present with that hub, or when nothing is agreed
and the fetch of this sync saw the hub list the file with that content
(3.2).

The last condition makes the hub, and a machine that only receives,
**keepers**: a file that vanishes from them is a loss. It shows as missing and
comes back with the next sync from a machine that has it. To delete a file
everywhere, delete it on a machine that works in the folder.

Deletions made before a path was agreed never spread, because nothing is
agreed. That covers every `missing` row from before this feature.

### 4.2 What is not a deletion

| Case | Why it is not seen as one |
| --- | --- |
| `offload` | `store.MarkOffloaded` sets `offloaded` before the unlink (`markForUnlink`), and `store.MarkMissing` changes only `present` rows. |
| An unmounted disk or an empty folder | `index.refuseStrangeFolder` and `index.ensureVolumeMarker` refuse the scan, and `SyncNode` checks `volmark.Validate` before it starts. |
| A file a scan could not read | `index.finalizeMissing` marks nothing unless the whole walk was clean. |
| A folder that moved | It is deletions at the old paths and new files at the new ones. The hub copies the content it already has. The count in 4.3 leaves moved files out. |
| A file gone from the hub's own disk | See 4.1. |

### 4.3 Very many at once

`D` is the number of deletions this machine would propose whose content is at
no other present path of the folder. `N` is the number of paths agreed as
present. The laptop sends none of its proposed deletions when `D > 20` and
`D > N / 10`. Both numbers are a guess (question 2).

New files and edits still sync. `squirrel status` and the sync report say how
many deletions wait and why. The user either puts the files back, or runs
`squirrel sync <volume> --confirm-deletions`, which sends them in that run.
Nothing is stored: a later run counts again. Deletions that are passed on are
not counted, because the machine that made them counted them.

## 5. Conflicts

The second file is named

    <stem> (edited on <node name>, <day> <Month>)<extension>

for example `plan (edited on desktop, 29 December).txt`. The node name is the
sender's (`nodeNameRE` allows letters, digits, `_` and `-`). The date is the
hub's, the month in English. The extension starts at the last dot, unless that
dot is the first character.

- **The name exists with other content:** add a number: `…, 29 December, 2)`,
  then `3`.
- **The name is longer than 255 bytes:** cut the stem at a character boundary.
- **The same conflict reaches the hub twice** (the first sync was cut off):
  before it makes a name the hub looks in the same folder for a present file
  with content `Y` whose name is a conflict name of this path. If there is one
  it answers with that name and asks for no upload.
- **A third machine edited too:** it gets its own file under its own name.
- **The copy cannot be written:** the entry is blocked as today, the sender
  keeps its file and the run is `partial`.

The same change on two machines is `Y = X`: nothing happens. Squirrel compares
no clocks and merges no content.

## 6. Why `offload` stays exactly as strict

Every proof `offload` reads, and what each step does to it.

| Proof | Read in | Steps 1 to 4 |
| --- | --- | --- |
| This machine's last successful push of the whole folder, and the runs open when it began | `LoadLastPush`, `store.LastSuccessfulWholeVolumePushRunID`, `store.ListRunsUnendedAtStart`, `freshnessFailure`, `overlapFailure` | `success` keeps its meaning (3.5). The fetch starts no run and writes no present row. A fetched file is first listed by a scan after the fetch, so it needs a push that starts after that scan, like any new file. |
| This machine's own coverage of the target | `store.ListDestinationRunIDs`, `CountsAsProof` | Written only by `phaseClose` after a successful push (`store.AdvanceDestinationVectorTo`). The fetch never writes it. |
| The origin of the content | `gate.origin`, `store.ContentIntroductionRunID` | Fetched content gets its row from a scan. Its origin is this machine and the run of that scan, or the origin the content already had here. Nothing a peer says sets it. |
| Age of the evidence | `staleEvidenceFailure` | Unchanged. |
| Fingerprints and keys on a destination | `store.ContentProofKeys`, `judgeRecords`, `methodVerified` | A sync with a machine never writes them. |
| The last look before the unlink | `markForUnlink`, `judgeHeld` | Unchanged: the machine must answer held for the path and content. After an edit or a deletion elsewhere the hub has the content only in history and answers "at another path", which `offload` refuses, as it does today after a replacement. |

A machine learns nothing about the safety of its own files from an incoming
list. The fetch writes files, `agreed_files`, `deleted_paths`, and takes rows
out with `store.SupersedeLivePath`. None of the functions above reads any of
them. A test in `offload` pins this: a gate over an index with and without
`agreed_files` and `deleted_paths` rows gives the same answer.

The hub's rules for `missing` and `offloaded` rows do not change, so what a
push proves is what it proves today.

Removing a replaced or deleted file (3.3, 3.4) is a new way for a file to leave
a disk. It is not `offload` and reads none of its proof. It removes one version
that the hub named in this sync, after the file hashed to that version and the
hub answered that it has those bytes now. Question 1 asks whether to keep that
version on the laptop instead.

The fetch takes the folder lock (`store.LockVolume`) and the offload lock
(`store.LockOffload`), as `restoreInto` does. If a scan holds the folder, the
sync skips the fetch and pushes.

## 7. When things go wrong

| Event | What happens |
| --- | --- |
| Cut during the fetch | Each file is placed with one rename. A staging file may stay behind, as with `restore`. A cut in 3.3 leaves at most a spare copy in `.squirrel-history`. A file placed without its agreement is listed by the next scan and agreed by the next push. |
| Cut during the push | As today: the hub ends the session (`endSession`) and keeps what arrived. Agreements exist only for answered entries. |
| Cut after the hub accepted a deletion | The laptop proposes it again. The hub answers `deleted`. |
| Cut after the hub placed a conflict copy | The next push gets the same name back (section 5). |
| Two machines sync at once | The hub's folder lock lets one session in (`claimVolume`); the other gets "already has an in-flight sync" and its run fails until the next scheduled sync. The fetch needs no session. If the hub changes between a laptop's fetch and its push, the push answers `behind` and the next sync repairs it. |
| Two machines edit one file | The first push keeps the name, the second is a conflict. |
| The laptop's index is installed from an older copy | Its agreements are deleted (2.4). The next plan carries every file. Equal files are agreed. An old copy is `behind` and replaced. A version the hub never saw becomes a conflict file. Files deleted since are missing and never agreed, so nothing is proposed; the hub's list marks them deleted. |
| The hub's index is installed from an older copy, or made anew | The epoch differs, so every laptop deletes its agreements with that hub. Files that differ become a conflict pair in which the hub's older version keeps the name. A path the laptop knows as deleted, which the hub lists again, stays deleted and is proposed again. Without the epoch, deleted files would come back. |
| An index file is copied back by hand | No epoch changes. Old agreements are judged by the rules in 3.1: an old copy is `behind`, an unknown version a conflict. A file deleted in between can come back, and can be deleted again. |
| A machine is set up again with an empty folder | It takes every file. It takes nothing that is deleted. |
| A machine is set up again with old files | Equal files are agreed, old copies are replaced, and a file that was deleted meanwhile is removed after the hub confirms it has the bytes. |
| The hub is away for weeks | Syncs fail as today. Nothing in the design counts time, so nothing expires. When the hub is back, each machine fetches and pushes. More conflicts and a larger `D` are likely. |

## 8. Fetching, and restoring from the hub's history

**Fetching.** The laptop calls `POST /v1/sync/files` and `POST /v1/sync/fetch`
with the token it already uses to push. These are the two calls
`squirrel restore --from <machine>` makes (`RestoreFromNode`). The fetch walks
the folder tree with `folders`, one request per depth, and goes into a child
whose hash differs from its own or that it does not have. It skips reserved
folders. It stages, checks and places each file with `restorePlacer`. When the
content is already at another path of the folder it copies it locally.

**Restoring a deleted file.** `squirrel restore` with the path named finds
the content in the machine's own `deleted_paths` row. `squirrel restore
--from <machine>` also finds it in the `deleted` list of that machine. The
bytes come by content from `/v1/sync/fetch`, which reads the hub's history
(tried, section 11), or from any destination that has the content. Restore
records the path as agreed deleted for every peer of the folder, so the next
push puts the file back on the hub and every machine takes it (3.1, 3.2).

A deleted file is restored only when its path is named, as a missing file is
today (`rowsToRestore`). A restore of a whole folder leaves deleted files
deleted. Earlier versions of an edited file are not covered: they are in the
hub's `.squirrel-history`.

## 9. What goes away

Measured with `wc -l` and a count of function lines.

| Part | Lines |
| --- | --- |
| `squirrel conflicts` and `squirrel conflicts resolve` (`cmd/squirrel/conflicts.go`, `conflicts_resolve.go`, `conflicts_test.go`) | 367 |
| The block on a path after a conflict: `store/contested_paths.go` and its test, the table, `agent/contested_test.go` | 571 |
| In `agent/sync.go` and `agent/way.go`: `dispositionForExisting`, `replacesOwnDelivery`, `heldBefore`, `contestedRefusal`, `collectContested`, `preStageConflicts`, `keepAsConflict`, `conflictRowForPreStage`, `downgradeToConflict`, `keepAside` | 174 |
| In `sync/node.go`: `recordContestedLocally`, `raiseContestedMarker`, `decodeHexOrNil`, `requireInlineTransfer` | 43 |
| Protocol versions 1 to 4, `negotiateProtocol`, the flat plan | about 150 (estimate) |
| The word "contested" in about a dozen more files (status, the dashboard, run reports) | about 100 (estimate) |

That is about 1,400 lines, all in step 2. The table `contested_paths` is
dropped by a migration. `.squirrel-conflicts` stays a reserved name, so files
already there are kept and not synced.

The rule that a folder goes in one direction is not code. It is the refusal in
`validateEntryOrigin` (tried, section 11) and two statements in the user
documentation. `validateEntryOrigin` can stay: a fetched file gets its origin
from the scan that lists it, so no entry names the receiver as origin.

## 10. The build

The order is: new files, edits, deletions, restore from history,
documentation. Fetching is not a step of its own: it is how step 1 works. The
other cut, a hub that pushes back, needs the hub to reach a laptop that has no
listener, and rules on the receiving side that step 2 would delete again.

Line counts are estimates from files of the same kind.

### Step 1: new files reach every machine

- `sync/fetch.go` (new, about 250): the walk, the list, taking a file where
  this machine has no row and no file. Called from `SyncNode` before the push.
- `syncproto/syncproto.go` (+30), `agent/fetch.go` (+70): `folders`.
- `store/restore.go` (+40): the present files of given folders.
- `cmd/squirrel/sync.go` (+20): the report says what was fetched.
- Tests (about 350): a new file is taken; a path with a `missing`,
  `offloaded` or `superseded` row is not; a file on disk with other content is
  left; a wrong hash is refused; nothing in `runs`, `files` or
  `destination_run_ids` changes; the gate test of section 6.
- Real programs: a hub agent on `127.0.0.1` and two machines without a
  listener, each with its own `HOME` and `--config`, in a temporary folder.
  One adds `cat.jpg` and syncs, the other adds `dog.jpg` and syncs, the first
  syncs again: both have both. Scan and sync again: every push ends
  `success` with no conflict. Delete `cat.jpg` on one machine, scan, sync: it
  does not come back.

What a user sees with only step 1: new files arrive everywhere. Edits and
deletions do not travel. An edit of a file that came from another machine ends
as today's conflict with a blocked path. Step 1 alone suits folders where
files are added, not changed.

Safe alone: it writes nothing into the index, replaces no file and removes
none. It brings back no file on the machine that deleted it, because a path
that has any row is left alone.

Two things to know. A file that was deleted on one machine before is still on
the hub, as today, so it reaches the other machines as a new file. And the
hub's sync to a machine that only receives fetches too: a file that is there
and that the hub's index has never listed comes back to the hub.

### Step 2: edits

- Migration and `store/agreed_files.go` (about 180), `nodes.index_epoch`.
- `agent/sync.go`: the rules of 3.1 replace the rules listed in section 9
  (about +200, −420). `agent/conflictname.go` (new, about 80).
- `sync/node.go` (+150): `agreed` in entries, the answers of 3.5, the full
  plan when nothing is agreed. `sync/fetch.go` (+150): replacing (3.3), the
  epoch.
- `store/proof.go` (+5): the install deletes agreements.
- The removals of section 9, and the reference pages that name them.
- Tests (about 700): every cell of 3.1 and 3.2 for present files; A, B, A, B
  on one path; each conflict name case; a cut at each numbered step of 3.3; a
  changed epoch; a laptop index from an older copy; the old version is
  unlinked only after the hub answered that it has it.
- Real programs: both machines have `plan.txt`. One edits it and syncs, the
  other syncs and has the edit. Both edit it, both sync twice: both have
  `plan.txt` and `plan (edited on …).txt` with the same two contents.

Safe alone: deletions still do not travel, so nothing is removed except a
version the hub has just replaced and confirmed.

### Step 3: deletions

- Migration and `store/deleted_paths.go` (about 120); `store.Upsert` and
  `store.RecordArrival` clear the mark (+15).
- `agent/sync.go` (+120): deletion entries, the `deleted` answer.
  `agent/fetch.go` (+40): the `deleted` list.
- `sync/node.go` (+120): what is proposed (4.1), the count (4.3).
  `sync/fetch.go` (+100): removing (3.4).
- `cmd/squirrel/sync.go` (+25): `--confirm-deletions`. `status` and the
  dashboard (+60): deletions that wait.
- Tests (about 550): the deletion column and row of 3.1 and 3.2; each row of
  4.2; the count with moved files; a machine that receives syncs proposes
  nothing; a file put back; a copy on a machine that missed the deletion; a
  cut between unlink and record; the hub without its history copy.
- Real programs: delete `cat.jpg` on one machine, scan, sync, sync the other:
  it is gone on both and in the hub's `.squirrel-history`. Delete thirty files
  of a hundred: the sync waits; `--confirm-deletions` sends them.

### Step 4: restore from the hub's history

- `sync/sync.go` and `sync/restore_peer.go` (about 120): deleted paths that
  are named; the agreement as deleted.
- Tests (about 200) and the scenario: restore the deleted `cat.jpg` on one
  machine, sync both: both have it again.

### Step 5: documentation

Each earlier step corrects the reference pages that the golden tests check and
every sentence it makes false. Step 5 rewrites the guide for syncing between
machines and the overview, and amends `design/positioning.md` ("never
propagates a delete"), `design/reference-setup.md` and
`design/ux-principles.md`. About 400 lines of text.

## 11. Tried with the real program

Three machines with their own `HOME`, config and index in a temporary folder,
the hub's agent on `127.0.0.1`.

1. Two machines each add a file and sync to the hub. The hub then syncs back
   to one of them: the plan fails with "origin_node … is the receiver's own
   node" (`validateEntryOrigin`).
2. A machine edits a file and syncs. The hub moves the old version to
   `.squirrel-history/run-<n>/`. `/v1/sync/held` for the old content answers
   "it has the file at another path of the volume", also for a path that
   never existed. `/v1/sync/fetch` for the old content returns the old bytes.
3. `squirrel index` on the hub lists the file in `.squirrel-history` as
   present.
4. A machine deletes a file, scans and syncs: the row is `missing`, the push
   succeeds, the hub keeps the file.
5. A file is removed from the hub's disk and the hub scans: `missing`. The next
   sync from a machine that has it brings it back.
6. A second machine writes a path the first one created: today the later
   writer takes the name, the earlier version goes to `.squirrel-conflicts`,
   and the path is contested on both.

7. A file that the hub got from one machine is copied into another machine's
   folder, as a fetch would place it, then scanned and pushed: the hub answers
   already correct and makes no conflict.

Not tried: two syncs at the same moment, an index installed from a snapshot,
and a sync that is cut off. Those claims are from the code.

## 12. Questions for the maintainer

1. **What happens to a replaced version on the laptop?** (blocks step 2)
   Today a laptop never replaces a file.
   - **a.** Remove it once the hub answers that it has it (3.3). About 60
     lines (estimate). The hub's history is then the only place with old
     versions.
   - **b.** Keep it in the laptop's own `.squirrel-history`. About 40 lines
     less (estimate). Every received edit then costs the old file's size on
     every machine, and nothing frees it.

   Recommendation: a. Deletions need the same removal anyway. The build
   follows a unless told otherwise.

2. **How many deletions are "very many"?** (blocks step 3)
   - **a.** More than 20 files and more than a tenth of the folder.
   - **b.** More than a tenth of the folder only. A folder of five files then
     waits after one deletion.
   - **c.** A config key. One more thing to set up.

   Recommendation: a, as constants. Both numbers are guesses.

3. **Should a file that just vanishes count as deleted?** (blocks step 3)
   The agreed behaviour is that a deleted file is deleted everywhere.
   Squirrel cannot tell a deletion from a file that a fault or another
   program removed. One such file is then removed on every machine and kept
   only in the hub's history.
   - **a.** As agreed. Deleting in the file manager works.
   - **b.** Deletions spread only through a command,
     `squirrel delete <path>`. No guess and no count of "very many", about
     150 lines less (estimate). Deleting in the file manager then does
     nothing on other machines.

   Recommendation: a, because the hub keeps every deleted file and
   `squirrel restore` brings it back.

4. **A file deleted on the hub itself comes back.** (blocks step 3)
   The hub cannot keep a copy of a file that is already gone from it, so the
   design treats it as a loss (4.1). The other choice lets a broken disk on
   the hub delete files everywhere. Recommendation: as designed. The cost:
   deletions are made on a working machine.

5. **The order is fetch, then push.** (step 1, decided)
   The agreed order was push, then fetch. Fetching first means the push
   already carries what the hub had, so a normal sync ends `success` in one
   run. It is as safe: the fetch never replaces a version the hub has not
   seen. Say so if the other order matters.

6. **History grows on every machine that is synced to.** (no step)
   The hub and a machine that only receives keep replaced and deleted files
   for good. That is the rule today for replaced files. A folder that is
   moved on a laptop leaves a second copy of each of its files in the hub's
   history. Freeing that space needs a retention command, which this design
   leaves out.

## 13. Least sure

- The hub treats a missing agreement plus an unknown version as a conflict.
  After a hub's index went back, that makes a pair for every file changed
  since, with the old version under the name. Nothing is lost, but it is
  untidy.
- The laptop's own check of "received a sync from another machine" (4.1)
  decides whether a vanished file is a deletion. A laptop that was once the
  target of a push stays a keeper, and its deletions never spread.
- An offloaded file whose path was deleted elsewhere stays listed as offloaded
  on that machine until it is restored.
- A file that a user turned back by hand to a version the hub had before, on a
  machine with no agreement for it, counts as an old copy and is replaced by
  the hub's version. The bytes stay in the hub's history.
- How the agent's scheduler shows a run that failed because the hub was busy,
  and how often a `partial` run after a conflict shows up in `status`.
- The line counts of steps 2 and 3.
