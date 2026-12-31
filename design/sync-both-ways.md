# Sync in both directions

Status: built, with its documentation. Code and other documents refer to sections
by number, so the numbers 9, 10 and 12 stay unused.

Several machines edit the same folder and sync through a hub. Each machine gets
every file, every edit and every deletion. No version is lost. `offload` stays
exactly as strict as it is today.

It is written against the code after the removal of the desktop app, hooks,
Kopia destinations, `squirrel audit`, `peer-sync history`,
`peer-sync pull-durability`, `dedup_strategy` and the packed format without
encryption, and after `squirrel restore --whole-computer` replaced
`squirrel recover`. All machines update together. The index migrates forward
only.

Every claim about today's code names the function it was read in. Section 11
lists what was tried with the real program. A *folder* here is what the code
and the commands call a volume. A *scan* is an index run.

## 1. The design in short

A sync is started by one machine toward another. This document calls the
machine that starts it the **laptop** and the machine it syncs to the **hub**.
The hub's own sync to a machine that only receives is the same pair with the
hub in the laptop's place.

A **keeper** is a machine that has received files of the folder from another
machine (`store.ListInboundRuns` is not empty for some peer). The hub and a
machine that only receives are keepers. A keeper never unlinks a file for a
sync and never takes a file that vanished from it for a deletion.

1. A sync **fetches** what the hub has, then **pushes** as today. The laptop
   makes every request, so the hub never has to reach it.
2. The hub decides the order of versions. It keeps every version it replaces
   and every deleted file in `.squirrel-history` (`moveToHistory`).
3. The laptop remembers, per hub and path, the version both last had: the
   **agreed version**. It sends it with every file. That tells an edit from an
   old copy.
4. A deletion is a file that is gone from a machine that is no keeper and that
   was agreed. The hub moves its copy to history and marks the path deleted.
   Other machines remove their copy only after the hub has read those bytes on
   its disk.
5. When two machines edit the same file, the first to reach the hub keeps the
   name. The second lands beside it under a name that says who edited it.
6. Fetching writes files and nothing that `offload` reads. A fetched file is,
   for the index, a file that appeared in the folder.
7. Each folder has a mode on its hub. Points 2 to 5 and sections 3 to 5
   describe a mutable path, and section 15 says what an archive changes.

## 2. What machines remember and tell each other

### 2.1 What exists and is used

| Need | Existing source |
| --- | --- |
| What is at a path now | the live row of `files` (`present`, `missing`, `offloaded`) |
| That a file vanished from the disk | `missing`, set by `store.MarkMissing` after a clean scan (`index.finalizeMissing`) |
| Earlier versions of a path on the hub | the `superseded` rows of the path, each with the run that superseded it (`status_changed_run_id`), and the files in `.squirrel-history` |
| Which folders differ | the folder hashes (`store.ComputeShallowHash`, `folderDigest`) |
| The bytes of any content the hub has, history included | `POST /v1/sync/fetch` (`openContent` reads `store.ListPresentByContent`, which covers reserved folders) |
| Whether the hub has a content | `POST /v1/sync/held`, see below |
| That an index went back in time | `peer_sync_state.last_shared_run_id`, which the hub writes at each successful close (`store.UpsertPeerSyncState`) and `refuseUsedRunNumber` reads |

**"The hub has it"** means, everywhere in this document: `/v1/sync/held` with
`read` answers held, or "it has the file at another path of the volume"
(`heldElsewhere`), for that content. The hub then has a present row with the
content and has just read the whole file of that row, and its hash is right
(`heldAfterRead`). A file whose size, time or place changed during the read does
not count. Where the file is damaged or can't be read, any other present row with
the content counts, once its file was read as well. A row in a
`.squirrel-history` folder below the top of the hub's folder never counts: it is
the history of a folder which lies inside, as a laptop's, and the laptop removes
those files. If none is good, the answer says what is wrong with one of them, and
the hub logs each. The hub's index does not change: the next full scan there
lists the damage.

Without `read` the hub reads no bytes and goes by size and time (`heldOnDisk`,
`sameContent`). `verify` asks that way, and so does a dry run of `offload`
(section 6). A hub that doesn't know the field refuses the request, and then the
laptop keeps its copy. So `read` needs no protocol number of its own.

In an archive, a laptop asks with `not_written_over` too before it replaces its
original. The hub then answers "not held" for a version that other content was
written over at that path (15.2), whatever copies it has. Every other question
leaves the field out.

Reading takes as long as the file is large. So the laptop asks before it takes the
folder lock, and gives the hub the ten minutes of any request plus a second for
each 10 MB. After that, as after any failed request, it keeps its copy, and the
sync goes on. The hub holds no lock while it reads, and stops when the laptop is
gone.

### 2.2 New table `agreed_files`

```sql
CREATE TABLE agreed_files (
    peer_node_id INTEGER NOT NULL REFERENCES nodes(id),
    volume_id    INTEGER NOT NULL REFERENCES volumes(id),
    path         TEXT    NOT NULL,
    blake3       BLOB    NOT NULL CHECK (length(blake3) = 32),
    deleted      INTEGER NOT NULL CHECK (deleted IN (0, 1)),
    PRIMARY KEY (peer_node_id, volume_id, path)
) STRICT, WITHOUT ROWID;
```

One row says: this machine and that peer last had `blake3` at `path`. With
`deleted = 1` it says: this machine knows that the path is deleted. Only the
laptop of a pair writes it. The hub keeps nothing per laptop.

Why nothing existing serves. A path that went A, B, A, B has two `files` rows,
and no row says which one was live at the last sync. A push that ended
`partial` leaves no mark per file. Without the agreed version the hub cannot
tell "this machine edited the file" from "this machine has an old copy".

The path is text and the content is a hash, so a row can be written for a file
that the index has not listed yet.

### 2.3 New table `deleted_paths`

```sql
CREATE TABLE deleted_paths (
    volume_id INTEGER NOT NULL REFERENCES volumes(id),
    path      TEXT    NOT NULL,
    blake3    BLOB    NOT NULL CHECK (length(blake3) = 32),
    PRIMARY KEY (volume_id, path)
) STRICT, WITHOUT ROWID;
```

One row, a **mark**, says: the file at `path` was deleted on purpose, and this
machine had this content there. Every machine has the table.

- A mark is written only by a deletion (3.1, 3.2, 3.5, and `squirrel delete`,
  4.1), and for a file which a replacement or a returning original takes away
  (15.2). A laptop writes it in the transaction that takes the path's live row
  out. For a deletion, the hub writes it once the file is in its history. After a
  cut in between, the next deletion finds the content in the history and writes
  the mark then.
- A mark is removed in the transaction that makes a row live at the path
  again (`store.Upsert`, `store.RecordArrival`) or in which the fetch puts a
  file there (3.2). That transaction also sets `deleted = 1` on every
  `agreed_files` row of the path. A file that is back at a marked path was put
  back on purpose, and every peer has to hear that.
- The hub treats a path as deleted only while it has the mark's content
  somewhere in the folder, the histories of 2.1 aside (`store.ListCopies`).
  Otherwise the path counts as never known. A restore is told of every mark, so that it can say
  that the content is gone (section 8).

Why nothing existing serves. `missing` means "this machine's scan found the
file gone". On a keeper that is never a deletion, and it must not spread. A path whose
only rows are `superseded` looks the same after a deletion and after a
replacement whose upload failed. A new value of `files.status` would need a
rebuild of `files` and a review of every query that reads a status.

**The state of a path** between a machine and one peer follows from the live row
and the agreement. `deletions.StateOf` names it. The fetch asks it for a path which
the hub lists as deleted (3.2), and a restore for a freed file (8).

| State | Live row | Agreement |
| --- | --- | --- |
| never shared | any or none | nothing agreed |
| shared | `present` | agreed |
| gone here, not told yet | `missing` or none | agreed |
| told, no answer | `missing` | agreed as deleted |
| deleted | none | agreed as deleted |
| freed here | `offloaded` | any but deleted |
| freed here, deleted elsewhere | `offloaded` | agreed as deleted |
| put back | `present` | agreed as deleted |

### 2.4 An index that went back

The hub's answer to the fetch carries two numbers of the last
sync it received from the asking machine for the folder, however that ended:
`last_sent_run`, the number the laptop gave it, and `last_received_run`, the
hub's own. Both are zero when it received none. The laptop reads them with the
first request, before it takes any lock, and compares them with its own runs to
that hub for the folder, which record the same pair (`store.PushedAs`):

- The numbers are not zero and the laptop has no run with that pair, or the
  number it gave is not below the one of the sync that asks: **its own index
  went back**.
- The laptop knows a later run of the hub than `last_received_run`
  (`store.LatestPeerRun`): **the hub's index went back**, or was made anew.

The last sync that ended `success` would not do: after an index went back the
syncs end `partial` for a while, and each of them would find the old number and
forget the agreements again.

The laptop deletes its `agreed_files` rows for that hub and folder before it does
anything else. When its own index went back, it deletes those for every machine, and
the folder's marks: they too can be older than the files. The fetch then writes new ones for every
file both have (3.2), and the report says that an index went back. A sync that
cannot read the numbers does not push in that run.

**A present file is agreed only while it is on the disk.** An older index lists files
that were offloaded since. The fetch looks at each file with one `Lstat` before it
agrees on it, so none of them is taken for a deleted one at the next scan. That is the
whole price; no scan of the folder has to come first. `store.PrepareSnapshotInstall`
deletes every agreement and mark too.

**An index copied back by hand after the last sync** has the right run numbers. When
files were offloaded after that copy, only the folder knows. So an offload writes its
run and the time it began into the folder's marker as `last_offload`, before it unlinks
a file, and refuses when it can't (`deletions.MarkOffload`). An index that does not
show the end of that run forgets as above, at its next sync or its next offload: it
has no such run, or has it as running or aborted, as a copy made during the offload
does. A sync that forgets adds its own
run to the entry: the index then counts as one that knows, and a copy put back once more
forgets again. Without the entry, the offloaded files would be deleted on every machine
and stay in the hub's history and its backups.
Not noticed: a marker that was copied back together with the index.

The marker is written under the folder's offload lock (`store.LockOffload`), by an
offload, a restore and a sync, so that none of them writes over what another noted. A
sync which finds the lock taken forgets and leaves the marker as it is: it sends no
deletion, and the next sync forgets again.

An offload that was killed shows no end either, so its index forgets too, though
nothing went back. The cost: files deleted on this machine and not synced yet stay on
the other machines and stay away here, until `squirrel delete` names them (15.3), and
a file edited here since the last sync ends as a conflict pair in which the older
version keeps the name. The next sync agrees on everything else again.

This is the guard against agreements that are older than the files. Without
it, a hub that went back would take every machine back, and a laptop that
went back would propose files as deleted that it has offloaded since.

### 2.5 Messages

One protocol number, raised when a message changes, except for a field which an
older version can ignore and still do the right thing. The hub answers a `begin`, or a
`/v1/sync/files` request with `folders`, that carries another number with an
error. It answers such a request from its index without a session, and refuses
while the folder has lost its marker (`requireFolder`).

| Message | Field | Meaning |
| --- | --- | --- |
| `FilesRequest` | `protocol_version` | See above. |
| `FilesRequest` | `folders: [{path, known}]` | Folders to describe, at most 1,000 in a request. `known` is the asker's hash of the folder. Without `folders` the answer lists the whole volume, which `restore` uses. |
| `FilesResponse` without `folders` | `deleted`, `last_received_run`, `last_sent_run` | Every mark of the volume, each with the size and time of its row, and the numbers of 2.4. |
| `FilesResponse` | `folders: [FolderDigest]` | One per asked folder, in order: both hashes and the child folders, as `folderDigest` returns them. `files` then holds the hub's present files directly in those asked folders whose shallow hash differs from `known`. |
| `PlanResponse` | disposition `behind` | 3.1. No upload. |
| `FilesResponse` | `last_sent_run`, `last_received_run` | 2.4. |
| `IndexEntry` | `agreed` (hex, empty when none) | The laptop's `agreed_files` row for the path. |
| `IndexEntry` | `agreed_deleted` (bool) | The same row. |
| `PlanRequest` | `dry_run` | The hub answers and moves nothing. |
| `PlanResponse` | `conflict` with `kept_as` | Section 5. |
| `PlanResponse` | `supersede` with `kept_as` | An original returns, and `kept_as` is where the hub's own version goes (15.2). |
| `HeldRequest` | `read` (bool) | The hub reads each file in full before it answers (2.1). |
| `HeldRequest` | `not_written_over` (bool) | A version written over at its path is not held (2.1, 15.2). |
| `FilesResponse` | `deleted: [{path, blake3}]` | The marks of the listed folders that count (2.3). |
| `PlanRequest` | `deletions: [{path, blake3}]` | Deletions the laptop proposes or passes on. |
| `PlanResponse` | disposition `deleted`; per deletion `deleted` or `kept` | 3.1. |
| `PlanResponse` | disposition `ignored` | 3.1. No upload. |
| `FilesResponse` | `mode`, `mutable_names` | The hub's setting for the folder (15.1). |
| `DeleteRequest`, on `/v1/sync/delete` | `volume`, `node`, `protocol_version`, `files: [{path, blake3}]`, `dry_run` | A laptop deletes files on the hub (15.3). |
| `DeleteResponse` | `deleted`, `left: [{path, why}]` | What the hub did with each file. |

`known` is `store.ComputeShallowHash` over the laptop's present and offloaded
files directly in the folder. The hub's hash covers its present files. A
folder that the laptop does not have gets the hash of no files.

## 3. One path, every case

`X` is the content the hub has at the path. `Y` is the content the laptop
sends, `A` the agreed version, `W` the content of a deletion, `W'` the content
of a mark. "—" is a combination that cannot occur.

### 3.1 The hub receives an entry or a deletion

| The hub has ↓ | `Y = X` | nothing agreed | edit (`Y ≠ A`) | unchanged (`Y = A`) | deletion of `W` |
| --- | --- | --- | --- | --- | --- |
| present, `X = A` | — | — | **replace**: `X` to history, `Y` takes the name | already correct | `W = X`: **deleted**. Else `kept` |
| present, `X ≠ A` or nothing agreed | already correct | earlier version: **behind**. Else **conflict** | earlier version: **behind**. Else **conflict** | **behind** | `W = X`: **deleted**. Else `kept` |
| missing, offloaded, tombstoned or lost | take `Y` | take `Y` | take `Y` | take `Y` | `kept` |
| marked deleted with `W'` | — | `Y = W'`, or `Y` was here before and the folder still has its content: answer `deleted`. Else take `Y` | `agreed_deleted`: take `Y`. Else as the cell to the left | as the cell to the left | `W` was here before: **deleted**. Else `kept` |
| never known, or only `superseded` rows and no mark | — | take `Y` | take `Y` | take `Y` | `W` was here before and the history has it: **deleted**. Else `kept` |

- **Was here before**: the hub has a `superseded` row with this path and
  content `Y`.
- **Earlier version**: `Y` was here before, and either nothing is agreed, or
  the hub's row for `A` at this path was superseded in an earlier run than its
  row for `Y`. A machine that turns its file back to an older version on
  purpose therefore gets a conflict, not `behind`.
- **Behind**: nothing changes on the hub, and no upload. The laptop records
  `Y` as agreed, and its next fetch replaces the file.
- **Something in the way**: the hub has no live row at the path, `Y` was here
  before, and a listed file of another machine or of the hub stands where `Y`
  needs its place: below a folder at the path, or at the name of a folder
  above it. The answer is **behind**, whatever is agreed. A `Y` that is new in
  the place of a folder with such files is a **conflict**: the folder stays, and
  `Y` lands at the conflict name. Any other `Y` moves what is there to history
  (`clearTheWay`). A file with an ignored name in the folder counts for nothing.
- **Damage** is different content whose size and modification time both
  stayed the same (`store.FileRow.DamagedInto`). An edit changes one of the
  two. The time alone does not tell them apart: every file of a package or of
  an archive with fixed times keeps its time through an update. Damage never
  replaces a good version. Two rules follow, and both go before the table:
  - The hub's live row has the size and the time of its row for `Y`, which it
    replaced: the hub takes `Y` back and moves the damaged `X` to history. It
    does not answer `behind`.
  - `Y ≠ X`, and `Y` has the size and the time of the hub's row for `X`: a
    **conflict**, also where `X = A`. Both are kept.
- **Conflict**: `X` keeps the name and `Y` lands at the conflict name
  (section 5).
- **Deleted** (deletion): the hub moves the file to history
  (`moveToHistory`), which takes the row out, writes the mark with `X`, and removes the
  folders that this left empty. On a machine that ignores `.DS_Store`, a folder with
  only that file in it counts as empty, and the file goes with it. A folder with
  anything else in it stays, also with a hidden file, and so does the synced folder
  itself.
- **Answer `deleted`** (entry): nothing changes on the hub, and no upload.
  The laptop records `Y` as agreed, and its next fetch removes the file.
- **Take** for a `missing` or `offloaded` row is today's code unchanged
  (`classifyMissingPath`, `clearTheWay`). Taking `Y` at a marked path removes
  the mark (2.3).
- **Before the hub replaces a file or deletes it, it hashes it**
  (`rehashSource`, as `preMoveSupersedes` does today). If the bytes are not
  `X`, someone edited the file on the hub since its last scan: the edit is
  listed at once, a replace becomes a conflict and a deletion is answered
  `kept`. Other bytes under the size and the time of `X` are damage: they go to
  history with their own hash, and the replace goes on. If the file is gone, a
  replace places `Y` as today and a deletion is answered `kept`. So is a deletion
  that meets a file which no scan has seen.
- **A file no scan of the hub has seen** at the path of an entry is listed
  before anything is decided, as made on the hub (`listUnlisted`). Then the
  table applies: a new one is a conflict and keeps its name, and one with the
  content `A` is replaced by an edit. Where the disk takes the path for another
  spelling of a listed file, that file goes to history as today.
- **A replaced file passes on its permissions** to the version that replaces it,
  on the hub and on the laptop (3.3). Permissions are not sent.
- **A file saved on the hub after the plan** at a path whose upload is on its
  way stays and is listed, and the upload is refused. The next sync decides
  (`placeAt`).
- **An ignored name stays on its machine.** `ignored_names` in the config lists file
  names, by default `.DS_Store` on macOS, and each machine has its own list. A scan
  lists no such file. Entries from before become `superseded` rows, and what was agreed
  about them is forgotten, so none of them counts as missing or deleted
  (`store.RetireNames`). A push does the same before it lists what to send. Offloaded
  rows stay, and so does what `.squirrel-history` lists. A machine takes no file whose
  name it ignores, in a fetch or in a restore that doesn't name it, and `offload` picks
  none. The hub takes none that is sent to it: it answers `ignored`, the push ends
  `partial`, and the report says once which names, as the setting has to be the same on
  both. So such a push never counts for `offload`.
- **The side files of a database stay on their machine too** (3.6). They are in
  the index and in the backups. A push to a machine leaves them out.

### 3.2 The laptop reads the hub's list (the fetch)

`C` is the content of the laptop's row at the path. `A` counts only while the
agreement is not marked deleted. For a marked path the columns compare `X`
with `W'`. The fetch replaces and removes first, then takes.

| The laptop has ↓ | hub lists the same content | hub lists other content `X` | hub lists the path as deleted |
| --- | --- | --- | --- |
| no live row and no mark | — | **take** `X`, with the three checks below | nothing on the disk: set the agreement to deleted. Else leave |
| present, unchanged (`C = A`) | record `C` as agreed | **replace** `C` by `X` (3.3) | **remove** (3.4), whatever `W` is |
| present, other: edited, never agreed, or agreed as deleted | record `C` as agreed | leave; the push decides (3.1) | agreed as deleted: leave, the push puts the file back. Else `W = C`: **remove** (3.4). Else leave; the push decides |
| missing, agreed `A` | record `C` as agreed and leave; the push proposes the deletion. A keeper **takes** `X` | `X = A`: as the cell to the left, without the record. Else **take** `X`: an edit wins over a deletion | record the deletion |
| missing, never agreed | leave. A keeper **takes** `X`, and so does an archive (15) | `X` was here before: as the cell to the left. Else **take** `X` | `W = C`, or nothing on the disk: record the deletion. Else leave |
| marked deleted with `W'` | agreed as deleted: **take**, it was put back elsewhere. Otherwise stay deleted; the push passes the deletion on (4.1) | **take** `X` | set the agreement to deleted |
| offloaded, tombstoned or lost | record `C` as agreed | leave; it keeps its version | `W = C` or `A = C`, and nothing on the disk: set the agreement to deleted, with `C`; the row stays. Else leave |

- A path the hub lists neither as a file nor as deleted: nothing. The push
  sends it.
- **The walk** asks for the folders from the root down, and skips a reserved one
  and one whose deep hash equals the laptop's.
- **A taken file** gets the hub's modification time.
- **Three checks before a take.** The path passes `restorablePath`. The
  machine has no `offloaded` row with content `X` in the folder; if it has,
  the file is not taken and the report names it. The directory has no entry
  with the same folded name (`foldedName`), which also covers a file that the
  index has not listed and a name in another spelling; if it has, the file is
  left and the report names it. That check looks at every folder above the file
  too, since `restorePlacer` writes through a link and into a folder of any
  spelling. No file is hashed for these checks.
- **Recording a take, a replace or a removal** is one transaction: take the
  path's live row out (`store.SupersedeLivePath`), remove or write the mark,
  write the agreement. The fetch writes no present row; the next scan lists
  the file as one that appeared. After the fetch the laptop fills the folder
  hashes (`store.FillUnknownFolderHashes`).
- **A machine without the file hears of its deletion** where it lists the folder. The
  same file, added there later, then counts as put back. A folder that is the same on
  both machines is listed only where this one offloaded a file which is not
  agreed as deleted.
- A deletion that was sent and got no answer stays recorded as sent, while the hub
  still lists the file. The push sends it again.
- **Recording a deletion**: take the live row out if there is one, write the
  mark with the content this machine had, set the agreement to deleted.
- **Equal hashes write agreements.** When the hub's deep hash of a folder
  equals the laptop's, every present file below it is recorded as agreed.
  When the hub's shallow hash equals `known`, every present and offloaded
  file directly in it is. One statement per folder; it writes only rows that
  differ. This repairs an agreement that a cut push left behind.
- **The hub has a version this machine made later.** In the row "present,
  other", when `X` was at this path on the laptop before and the laptop's row
  for `A` was superseded in an earlier run than its row for `X`, the laptop
  records `X` as agreed. Its file was made from `X`, so the push replaces. A
  push whose answer was cut, followed by another edit, then makes no conflict.
- A sync never changes an offloaded row.
- A file that stands at an offloaded path, as after a restore that no scan has
  listed yet, is left without a record. The next scan lists it, and the fetch
  after it decides as for any present file. Recorded as deleted while it stands
  there, it would count as put back.
- **Damage is left alone.** When the hub lists other content `X` with the
  size and the time of the laptop's own row for `C`, the laptop keeps its
  file, and the push decides (3.1). That goes before the cells "replace". A file that
  is missing here has nothing to keep, so it takes `X`.
- **Missing and never agreed** is a file deleted before the first sync with
  agreements, one renamed before its first sync, or one whose agreement was forgotten
  (2.4, 4.2). On a keeper and in an archive it comes back like an agreed one, by the
  content of its own row. Elsewhere the hub's `X` stays away only when the laptop's index has a row for `X` at this path. Otherwise a name
  used once, such as that of a screenshot, would keep out every later file.
  A file that a restore couldn't bring back (4.2) was never lost on purpose: the
  laptop takes it, the same content too.

### 3.3 Replacing a file on the laptop

1. Fetch `X` to a staging file and check its hash (`restorePlacer`).
2. Take the folder lock, and stop if the index lists another version by now. Hash
   the file at the path. If it is not `A`, or the file is gone, stop
   and drop the staging file. The next scan lists what is there.
3. Rename the old file to `.squirrel-history/run-<n>/<path>`. `<n>` is the
   laptop's sync run, which begins before the fetch. A database in use stays
   where it is (3.6).
4. Place `X` at the path without replacing (`renameNoReplace`).
5. Record (3.2), and give `X` the permissions of the old file.

The old file stays in the history, where 3.7 looks after it.

### 3.4 Removing a deleted file on the laptop

1. Unless this machine is a keeper: the hub must have `C` (2.1), for which it reads
   its copy. If not, the file stays at its path, and the report says why.
   After three questions in a row without an answer the fetch gives up, as after three
   failed transfers, and the sync ends `partial`.
2. Hash the file at the path. If it is not `C`, or the file is gone, stop.
   The next scan lists what is there, and 3.2 applies again.
3. Rename the file to `.squirrel-history/run-<n>/<path>`. A database in use
   stays where it is (3.6).
4. Record the deletion (3.2), with `C`.
5. Remove the folders that this left empty, as on the hub (3.1). The folder lock is
   held until here. The file stays in the history, where 3.7 looks after it.

The file leaves its path before the index says so. A cut between 3 and 4
leaves a row that says present for a file that is gone. The next scan marks it
`missing`, the push proposes the deletion, and the hub answers `deleted`.

### 3.5 After the push

- An entry answered already correct, or copied on the hub: the laptop records
  `Y` as agreed when the plan answer arrives. An entry that is uploaded: when
  the hub answered the upload, for which it hashed the bytes. So a sync that is
  cut later leaves no agreement behind, and the next edit replaces.
- The last check of the push (`/v1/sync/verify`) records the agreement for every
  path that it confirms. That covers an upload which the hub stored and whose
  answer was lost, so turning that edit back counts as an edit.
- `behind` and `deleted` for an entry: the laptop records `Y` as agreed. Either ends the
  sync `partial`, also for a deleted file which this sync's fetch had to leave (3.4). The
  hub may have no good copy of it, and `status` and `offload` read a success as the word
  that it has.
- `conflict`: after the upload is verified, the laptop checks `kept_as` with
  `restorablePath`, renames its own file to it, takes the old row out,
  deletes the agreement of the path and records `Y` as agreed at `kept_as`.
  The next fetch takes the hub's version as a new file. If the name is taken
  on the laptop, the file stays and the next sync repeats the answer. If it is
  taken by the same content, which a cut sync and the fetch after it leave
  behind, the file at the path leaves as in 3.3. A database in use stays at its
  path, and the next sync repeats the answer (3.6).
- A deletion answered `deleted`: the laptop records the deletion (3.2). A
  deletion answered `kept` changes nothing.

A push ends `success` exactly as today: only when the hub has every present
file of the laptop at its path. An answer `behind`, `conflict` or `deleted`
for an entry makes the run `partial`.

**A sync that fetched, replaced or renamed something ends with a shallow scan** of the folder, after
its own run has ended (`listFetched`). From then on a fetched file that is
deleted or renamed has a row and stays away. The scan comes after the push, so
the fetch itself writes nothing, and a fetched file still needs the next push
before `offload` frees it. A scan that fails changes no status, and the report
and the agent's log say so.

A fetch that fails, as a whole or for one file, does not stop the push. The
report names the failure and the run ends `partial` at best. A file that is
left on purpose (3.2) is a line in the report and changes no status.

The fetch takes the offload lock once its walk has found something to do, as the
agent starts the syncs of one folder to several machines at once, and each would
give up its fetch while another one only reads. It holds that lock until it ends,
and the folder lock only while
one file gets its place. So a first fetch that takes hours keeps out no scan
and no incoming sync, and another sync of the folder pushes without a fetch.
While a scan or an incoming sync holds the folder, the fetch waits up to five
minutes. Then it stops, the report says so, and the push goes on.
`--dry-run` lists what the fetch would take, replace and remove, and changes
nothing.

### 3.6 A database in use

A program that works on a database `X` keeps its newest writes in files beside
it: `X-wal` and `X-shm`, or `X-journal`. A sync that changes `X` alone while
the program has it can break the database for the next program that opens it,
or lose what the program saves next (section 11, number 8).

**A sync leaves a database alone while it is in use.** It doesn't replace it,
rename it, remove it or put a new file at its path. The report names the file
and says why, and the next sync tries again.

- **In use** is one of two things (`sqlitefiles.InUse`). Another process holds
  one of the locks that SQLite takes on a database: `F_GETLK` at offset
  `0x40000000` over 512 bytes, where an error counts as held. Or `X-wal` or
  `X-journal` doesn't start with a zero byte: it has writes that `X` may lack.
  The lock is asked only where one of the two files is there, so an ordinary
  file is never asked. Both count, since a transaction with the default journal
  writes a journal that starts with a zero byte until it commits.
- **Where**: a replacement (before the download and at the rename), a removal,
  a renamed conflict, a file that arrives at a free path beside such a file,
  the removal of a waiting file (3.7), and `offload`.
- **Look, rename, look again.** A program can open the database in between.
  `moveUnused` looks once more by the new name and renames the file back when
  somebody has it by then.
- **Side files stay on their machine.** A push to a machine leaves out every
  `*-wal` and `*-shm` file, and `*-journal` where its database is in the same
  folder. A laptop fetches and removes no `*-wal` or `*-shm` file, and `restore
  --from <machine>` brings one only when it is named. `offload` picks no side
  file. They stay in the index and go into backups, and `status` counts them as
  missing on a destination alone. So a database arrives without files that
  belong to another state of it.
- **A restore places none beside another version.** No `X-wal`, `X-shm` or
  `X-journal` of the backup lands while a file is at `X` that this restore neither
  placed nor found right, with and without `--in-place`: one that it doesn't
  bring, or one whose copy was damaged or didn't arrive. It looks at the moment
  of placing, so it places every database before the files beside it, and reads
  a pack that holds both twice. Each file left out is named as failed.
- **A restore moves them away.** Where it gives a file its place at `X`, the
  files `X-wal`, `X-shm` and `X-journal` move to the restore history first,
  unless this restore put them there or found them right: SQLite would work them
  into the restored `X` and break it. They go into the run folder of the old `X`,
  so the two still open as one database. They move before it, since SQLite
  deletes a `-wal` or `-journal` file whose database is gone: a crash in between
  leaves them in the history and the old `X` at its path. Where the old `X`, or
  one of them, can't move, those that did go back. Where no file is at
  `X`, they move as soon as the restore sets out to bring `X`, so the backup's
  own `X-wal` finds its path free. A sync's fetch leaves them where they are. A
  restore doesn't look for a program that has `X` open: what that writes
  afterwards goes into the old files in the history, or fails.

What this costs: what a program holds in its `-wal` reaches another machine
only once it is written into the database, at a checkpoint or when the program
closes it. While a database stays behind here because it is in use, the hub
answers `behind` and the sync ends `partial`, so nothing that is new on this
machine counts as on the hub before a sync succeeds. What a crash left in a
`-wal` keeps its database as it is until some program opens and closes it.

### 3.7 The old file waits

A program can keep a file open that a sync replaces or removes. Unlinked at
once, the old file has no name left, and what the program writes into it
afterwards is lost when it closes (section 11, number 9). So a machine that is
no keeper sets the old file aside, and removes it only later.

- **Setting aside is all that 3.3, 3.4 and 3.5 do.** The old file moves into
  `.squirrel-history/run-<n>/` and stays there.
- **`keep_replaced_for`** under `[volumes.<name>]` says for how long at least,
  by default `"24h"`. With `"0s"` the file goes in the same sync, by the same
  steps, and what a program writes into it after that is lost. On a keeper the
  setting has no effect: its history stays.
- **A waiting file** is a file below `.squirrel-history/` on a machine that is
  no keeper. Nothing new is stored for it: the scan at the end of the sync
  (3.5), which a removal causes too, lists it there as present, with its
  content, size and time. That row is the **last look**.
- **Each sync to a machine settles the waiting files** before it fetches
  (`settleWaiting`), and once more after that scan for the files that it set
  aside itself. A file is due when its row was first listed at least
  `keep_replaced_for` ago (the start of the run in `first_seen_run_id`), the
  file still has the row's size and time, and its bytes hash to the row's
  content. A file that isn't due waits for a later look. A dry run changes
  nothing.
- **The hub must have a folder of its own.** Over a network share a laptop's
  folder can be the hub's, and the hub then reads the very file that the laptop
  is about to remove. So before each removal the sync makes an empty folder
  `.squirrel-probe-…` at the root of its folder and asks the hub about it, as
  `offload` does. The file goes on the answer "no file at this path" alone. Where
  the hub sees the folder, where none can be made, and on any other answer, on
  none and on a late one, the file stays and the warning says why.
- **A late version comes back.** The file was set aside by run `<n>` from
  `<path>`, as its place in the history says. When it is due with other content
  than the version that run `<n>` took out of the index at `<path>`, a program
  wrote into it. Where the index has no such row, as after the path had the old
  content again, the content that the history listed first counts instead. The
  file moves back into the folder, to its old name when that is free, as after a
  deletion, and otherwise to the first free conflict name of section 5, with
  this machine's name and the day run `<n>` began. The next scan lists it, and
  it reaches the hub like any new file. At a marked path that is a file put back
  on purpose (2.3), so an edit wins over the deletion. This is the same in every
  mode of a folder, and needs no answer from the hub.
- **An unchanged file is removed once the hub has read it again.** The sync asks
  the hub of this sync whether it has the file's content, with `read` (2.1).
  Reading a large file takes long, so nobody holds the folder meanwhile. On
  "held" or "at another path" the sync takes the folder lock, looks again that
  the row and the file are as before, unlinks the file, takes its row out and
  removes the folders this left empty. On any other answer, and on none, the
  file waits. Where the hub lacks the version, the warning names one such file
  and the command that puts it back into the folder, under a free name of
  section 5. So a laptop removes nothing that the hub hasn't read, and the hub
  reads its copy at the time of the removal. A database in
  use stays (3.6). One warning counts the due files that stay, and says why the
  first one does. After three questions in a row without an answer the sync
  asks no more.

What the user sees:

- The sync report says for each file it replaced or removed that the old one is
  "kept in `.squirrel-history` for at least 24h", with the time as set, and
  gives the bytes kept. It names each late version that came back. With `"0s"`
  it promises no time.
- `status` has one line per folder, from the present rows below
  `.squirrel-history/`: how many files wait, their bytes, and how many were
  listed longer ago than `keep_replaced_for`, which a sync would have removed
  if it could. So a machine whose next sync never comes still names them. A
  local `index` lists them and settles none: that needs a sync.
- The guide says that a deletion or an edit from elsewhere frees no space on
  this machine before the first sync that much later, and that the folder
  `.squirrel-history` may be emptied by hand.

What can't go wrong:

- **An index that went back or was made anew** has no row for the file. The next
  scan lists it, and its time starts again. It can still be removed, since that
  needs only the hub's answer. A change from before the new index listed it
  can't be told from its old content, so such a file stays until the hub has
  that content.
- **A sync killed after a rename** leaves a file in the history that no row
  lists. The next scan lists it.
- **A sync killed while it settles** can leave a row whose file is gone or back
  in the folder. The next scan marks it `missing`.
- **A history that a person emptied** leaves rows without files. The next scan
  marks them missing, and nothing is proposed, because nothing below a reserved
  folder is ever agreed.
- **A laptop that becomes a hub** settles nothing from then on. Its waiting
  files are history like any other.
- **Two hubs.** A file that one of them lacks waits until a sync to the other.
- **A database that was set aside** goes the way of every waiting file. Side
  files appear in the history only where somebody opens a database there, and
  the hub doesn't have them, so they wait.

A waiting file is history like any other until it is removed: a push to a
destination sends it along (section 8).

## 4. Deletions

### 4.1 What a laptop proposes

A deletion of a path, with the agreed content as `W`, when all of this holds:

- the live row is `missing`,
- the path is agreed with this hub as present,
- the path is mutable, or its agreed content is at another present path of the
  folder (15.2),
- this machine is no keeper,
- no restore of the folder is unfinished (4.2),
- its directory has no entry with exactly this name, or a folder in which the index
  lists files: the file became a folder. The directory is read,
  because `Lstat` also finds another spelling on a disk that ignores case,
- every part of the path above the file that still exists is a real
  directory, not a link and not a file.

A machine also **passes on** a mark, with the agreed content as `W`, when the
path is agreed with that hub as present, or when 3.2 says so. The mark can have an
older version, and the hub would answer `kept` to that and bring the file back.

Before a deletion is sent, its agreement is set to deleted. A file put back after a lost
answer then counts as put back on purpose.

A keeper proposes no deletion, so that a broken disk of the hub deletes nothing
on other machines.

A file of the folder that vanishes from a keeper comes back with the next sync
from a machine that has it. Its row is `missing` after the keeper's next scan. Where
its content is at no other present path of the folder, reserved folders and the
histories of 2.1 aside, it counts as **lost**, also an old version in
`.squirrel-history`, which no sync brings back, and the scan says so: in the
output of `index` or `sync`
and in the agent's log. The same transaction raises a standing alarm under the
keeper's own node name (`store.MarkLost`), which names the first lost file and
counts the later ones. `status` and the TUI show it until `squirrel verify
clear-alarm <node name>`; a file that came back does not end it. A file renamed
or moved by hand on a keeper is no loss, though the old name comes back.
A file with an ignored name counts for none.

To delete a file everywhere, delete it on a machine that is no keeper, or run
`squirrel delete <volume> <path>...` on the keeper. The command does to each
named file what a laptop's deletion does (3.1): it checks the content, moves the
file to the history and writes the mark, so the next sync of each machine
removes its copy. It raises no alarm, and is recorded as a `kind='audit'` run
with a `delete` audit row. On a machine that is no keeper the command sends the
deletion to the hub instead (15.3).

Deletions from before a path was agreed never spread. That covers every
`missing` row from before this feature.

### 4.2 What is not a deletion

| Case | Why |
| --- | --- |
| A name that is now ignored | Its rows become `superseded` and its agreements go (3.1). |
| `offload` | `store.MarkOffloaded` sets `offloaded` before the unlink (`markForUnlink`), and `store.MarkMissing` changes only `present` rows. |
| The folder's disk is not mounted | `index.refuseStrangeFolder` and `index.ensureVolumeMarker` refuse the scan, and `SyncNode` checks `volmark.Validate`. |
| A disk mounted inside the folder is gone | Its mount point is an empty directory: 4.3. |
| A directory was replaced by a link or a file | 4.1, last condition. |
| A restore of the folder hasn't finished | The marker says so (`volmark.Marker.UnfinishedRestore`) until a restore of the whole folder ends it. An index marks nothing as `missing` meanwhile, and no deletion or mark is sent. A file that the source lacks or has only damaged ends the waiting: it is marked `missing` under the restore run and its agreements go, so it is never proposed, and the fetch takes it again (`store.GivenUpByRestore`). |
| A file a scan could not read | `index.finalizeMissing` marks nothing unless the whole walk was clean. |
| A folder that moved | It is deletions at the old paths and new files at the new ones. The hub copies content it has. |
| A file gone from a keeper | 4.1. |
| A restore wrote a new marker into an empty folder | The new marker has no `last_offload`, so an index which went back would count as current (2.4). Before it writes the marker, the restore drops the agreements of the rows that the index has as `missing` (`store.ForgetAgreedOnMissing`), and keeps what it knows of freed files deleted elsewhere (8). A deletion of which no machine had heard then doesn't travel: the file stays on the other machines, and here it is "missing, never agreed" (3.2). |
| An index run wrote a new marker into a folder without one, as after a copy to a new disk | As above, and the run can record more files as missing after it. So the index forgets everything first, as in 2.4 and at the same cost. A keeper forgets nothing: it proposes no missing file (4.1), and its marks tell the other machines what was deleted. |

### 4.3 Deletions that wait

Proposed deletions wait, and none of them is sent, in two cases. In an archive
none is proposed that could wait (15.2).

- **Very many.** `D` is the number of proposed deletions whose content is at
  no other present path of the folder. `N` is the number of paths agreed as
  present. They wait when `D > 20` and `D > N / 10`.
- **An empty directory.** For each proposed deletion take the nearest
  directory above it that still exists. When that directory has no entry at
  all and more than 20 proposed deletions lie below it, those wait.

Both numbers are constants. New files and edits still sync. `squirrel status`
and the sync report say how many deletions wait and why. The user puts the
files back, or runs `squirrel sync <volume> --confirm-deletions`, which sends
them in that run. A later run counts again, without those that were sent before and
got no answer: a confirmation outlives a lost connection. Deletions that are passed on
never wait.

Not covered: a disk mounted inside the folder with 20 files or fewer, or one
whose mount point is gone too. Its files are deleted on the other machines
and kept in the hub's history. When the disk is back, the files are at marked
paths again, which is "put back on purpose" (2.3), and every machine gets
them again.

## 5. Conflicts

The second file is named

    <stem> (edited on <node name>, <day> <Month>)<extension>

for example `plan (edited on desktop, 29 December).txt`. The node name is the
sender's (`nodeNameRE` allows letters, digits, `_` and `-`), or the hub's own for
a version of its disk which makes way for an original (15.2). The date is the
hub's, the month in English. The extension starts at the last dot, unless that
dot is the first character.

- **The name exists with other content:** add a number: `…, 29 December, 2)`,
  then `3`. Names are compared folded (`foldedName`).
- **The name is longer than 255 bytes:** cut the stem at a character boundary.
- **The same conflict reaches the hub twice** (the first sync was cut off):
  before it makes a name the hub looks in the same folder for a present file
  with content `Y` whose name is a conflict name of this path. If there is one
  it answers with that name and asks for no upload.
- **A third machine edited too:** it gets its own file under its own name.
- **The copy cannot be written:** the entry is blocked as today, the sender
  keeps its file and the run is `partial`.
- **The hub warns about its own changed files** (`collectDriftWarnings`) only for
  damage and for missing files. An edit made there, one that a sync brought and
  one that the hub fetched are no reason for a warning.

The same change on two machines is `Y = X`: nothing happens. Squirrel compares
no clocks and merges no content.

## 6. Why `offload` stays exactly as strict

| Proof | Read in | With syncs in both directions |
| --- | --- | --- |
| This machine's last successful push of the whole folder, and the runs open when it began | `LoadLastPush`, `store.LastSuccessfulWholeVolumePushRunID`, `store.ListRunsUnendedAtStart`, `freshnessFailure`, `overlapFailure` | `success` keeps its meaning and is harder to reach (3.5). The fetch is part of the laptop's sync run and writes no present row. A fetched file is first listed by a scan after the fetch, so it needs a push that starts after that scan, like any new file. |
| This machine's own coverage of the target | `store.ListDestinationRunIDs`, `CountsAsProof` | Written only by `phaseClose` after a successful push (`store.AdvanceDestinationVectorTo`). The fetch never writes it. |
| The origin of the content | `gate.origin`, `store.ContentIntroductionRunID` | Fetched content gets its row from a scan. Its origin is this machine and the run of that scan, or the origin the content already had here. Nothing a peer says sets it. |
| Age of the evidence | `staleEvidenceFailure` | Unchanged. |
| Fingerprints and keys on a destination | `store.ContentProofKeys`, `judgeRecords`, `methodVerified` | A sync with a machine never writes them. |
| The last look before the unlink | `markForUnlink`, `asker.judge` | Stricter: the machine must answer held for the path and content, and it reads its file in full first (`read`, 2.1). After an edit or a deletion elsewhere the hub has the content only in history and answers "at another path", which `offload` refuses, as it does today after a replacement. |

`offload` asks about up to 200 files and 1 GB at a time, a larger file alone, and
waits for the answer as long as section 2.1 says for those bytes. A file that no
answer came for stays. An answer is used for one minute. Where the reading took
longer than that, `offload` asks once more without `read` about the files that
passed, so that no removal rests on an older answer. A dry run asks without
`read`.

A machine learns nothing about the safety of its own files from an incoming
list. The fetch writes files, `agreed_files` and `deleted_paths`, and takes
rows out with `store.SupersedeLivePath`. None of the functions above reads
any of them. A test in `offload` pins this: a gate over an index with and
without rows in the two tables gives the same answer
(`TestWhatPeersAgreedOnProvesNothing`).

The hub's rules for `missing` and `offloaded` rows do not change, so what a
push proves is what it proves today. The changes to `offload` itself only add
checks. It picks no side file and leaves a database in use alone (3.6). It also
leaves a file that changed in the last seven days (`offload_min_age`), which a
program may still have open.

Removing a waiting file (3.7) is a way for a file to leave a disk. It is not
`offload` and reads none of its proof. It unlinks one file whose bytes hash to a
version that the hub has just read (2.1), which is more than `offload` asks for.
A keeper never does it. A waiting file proves nothing to `offload`, which reads
no history row, and the count of offloaded files that nothing holds leaves it
out (`offload.Unheld`).

The fetch takes the offload lock (`store.LockOffload`), as `restoreInto`
does, until it ends. For each file that gets its place it also takes the
folder lock (`store.LockVolume`), which a scan and an incoming sync take. The
open run of the sync keeps `offload` out until the push has ended
(`store.BeginOffloadRunIfClear`).

## 7. When things go wrong

| Event | What happens |
| --- | --- |
| Cut during the fetch | Each file is placed with one rename. A staging file may stay behind, as with `restore`. A cut in 3.3 or 3.4 leaves at most a file in `.squirrel-history`, which 3.7 looks after once a scan has listed it. A file placed without its record is listed by the next scan and agreed by the next fetch. |
| Cut during the push | As today: the hub ends the session (`endSession`) and keeps what arrived. The next fetch finds equal hashes and writes the agreements (3.2). |
| The answer to one upload is lost | The last check finds the file on the hub and records the agreement (3.5). |
| Cut after the hub accepted a deletion | The laptop proposes it again. The hub answers `deleted`. |
| The hub can't move a deleted file to its history | It answers `kept`, and everything else syncs. The next sync asks again. |
| Cut after the hub placed a conflict copy | The next push gets the same name back (section 5). |
| Two machines sync at once | The hub's folder lock lets one session in (`claimVolume`); the other gets "already has an in-flight sync" and its run fails. The fetch needs no session. If the hub changes between a laptop's fetch and its push, the push answers `behind`. |
| Two machines edit one file | The first push keeps the name, the second is a conflict. |
| The laptop's index is installed from a snapshot or copied back | 2.4 deletes its agreements. Equal files are agreed again. An old copy is `behind` and then replaced. A version the hub never saw becomes a conflict file. A file that is gone is never agreed, so nothing is proposed. |
| The hub's index is installed from a snapshot, copied back or made anew | 2.4 deletes each laptop's agreements with it. Files that differ become a conflict pair in which the hub's older version keeps the name. A path the laptop has marked, which the hub lists again, stays deleted and is passed on again. |
| A machine is set up again with an empty folder | It takes every file and nothing that is deleted. |
| A machine is set up again with old files | Equal files are agreed, old copies are replaced, and a file that was deleted meanwhile is removed after the hub has its bytes. |
| The hub is away for weeks | Syncs fail as today. Nothing in the design counts time, so nothing expires. |

## 8. Fetching, and restoring from the hub's history

**Fetching.** The laptop calls `POST /v1/sync/files` and `POST /v1/sync/fetch`
with the token it already uses to push. These are the two calls
`squirrel restore --from <machine>` makes (`RestoreFromNode`).

**Restoring a deleted file.** `squirrel restore` with the path named finds
the content in the machine's own mark (`namedAndGone`), from the hub and from any
destination. `squirrel restore --from <machine>` also finds it in the `deleted`
list of that machine, so a machine that never had the file gets it too
(`addDeleted`). The bytes come by content from `/v1/sync/fetch`, which reads the
hub's history. A copy there that is damaged or gone fails the file.

- A named path takes the deleted files at and below it where the machine asked
  lists no present file at or below it: a deleted file, or a folder that is gone
  as a whole. A file with an ignored name counts for nothing. In any other folder they stay
  deleted, and the report counts them. So a restore of a folder after a disk
  failure brings back nothing that was deleted and synced from it. A restore
  without a path, or of `.`, takes none.
- A file which was offloaded here and deleted or renamed elsewhere since counts as
  deleted too: a restore without a path, or of a folder above it, leaves it out,
  from a machine, a mirror and a packed destination alike. The report counts such
  files and says how to get one. A path that names the file takes it, and so does a
  restore from a machine on which it was put back: that machine lists a file at
  the path, and the path is agreed as deleted with it. Another hub, which never
  heard of the deletion, may still list the file, and from it the file stays out.
  The folder does not wait for it (4.2). The restore knows of the deletion when a
  sync of this machine heard of it.
- From a machine, a folder that is gone there as a whole comes back by its name with
  such files in it, as with deleted files (`addDeleted`). From a mirror or a packed
  destination they stay out.
- A freed file counts as deleted elsewhere only in the version that was deleted or last
  agreed on. One which reached only a destination comes back with its folder, also
  where an earlier file at its path was deleted.
- From a machine, a named folder also takes the files below it that the index
  records as `missing` and that machine lists, in the version it has now. So a
  folder whose deletions still wait comes back by its name. A restore without a
  path counts those files and leaves them.
- A machine that never had the file has no mark that a file at the path would end
  (2.3). So before the restore places such a file, it sets the agreement of the
  path to deleted, for the machine asked and for each that the folder syncs to.
  The next fetch then leaves the file, and the push puts it back. A restore with
  `--to` or `--dry-run` writes nothing.
- A sync forgets those agreements when an index went back (2.4). So the restore
  refuses the deleted files, and with them the whole run, where the numbers in the
  answer say so: the machine has to sync first.

Earlier versions of an edited file are not covered: they are in the hub's
`.squirrel-history` and in its backups.

**The history goes to the backups.**

- A push to a destination sends, after the files of the folder, one file for each
  content in `.squirrel-history/run-…/` that the destination has no copy of
  (`historyToSend`), so every version the hub received is in its backups after
  their next push, and nothing empties them.
- An encrypted destination stores the content, and a mirror writes the file at the
  path it has in the folder, where the name guard lets a push move only the history
  names it writes, and only into its own run's history.
- The history adds nothing to the durability vector, and `offload` still wants a
  push that started with the file in the folder.
- `status` counts a content that only the history has as missing on a destination
  without a copy.
- A history file that is gone or changed is named in a warning and left out.
- An encrypted destination that lacks the pack or object of a version refuses the
  push, as for a file of the folder.
- `restore` of a named path whose versions were all replaced takes the last one, as
  an index installed from a snapshot has no marks.
- Manifest segments and receipts list the delta, so they don't name the history,
  and a recovery without any index snapshot doesn't find these files by name.

## 11. Tried with the real program

Three machines with their own `HOME`, config and index in a temporary folder,
the hub's agent on `127.0.0.1`.

1. Two machines each add a file and sync to the hub. The hub then syncs back
   to one of them: the plan fails with "origin_node … is the receiver's own
   node" (`validateEntryOrigin`).
2. A machine edits a file and syncs. The hub moves the old version to
   `.squirrel-history/run-<n>/`. `/v1/sync/held` for the old content answers
   "it has the file at another path of the volume". `/v1/sync/fetch` for the
   old content returns the old bytes.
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

8. A program on one machine has a database in `-wal` mode open. An edit of the
   database arrives from another machine and is placed beside the old `-wal`
   file. The program saves without an error. Whoever opens the database next
   gets "database disk image is malformed", and the following syncs carry the
   broken file to every machine. In a trial of 24 cases with plain renames, a
   database that moves away alone was malformed or silently replaced by old
   content in 6 of 6 cases with `-wal`, and lost rows in one with the default
   journal. A database that moves together with its side files was whole in all
   12, and the pair still opened under a new name with the late row in it.
9. A program has `log.txt` open for appending. An edit arrives from another
   machine and the sync ends `success`. The program writes one more line and
   closes without an error. The line is in no file afterwards. The same
   happens after a deletion.

Not tried: two syncs at the same moment, an index installed from a snapshot,
and a sync that is cut off. Those claims are from the code.

## 13. Decided, and known limits

Decided:

- The order is fetch, then push. The push then carries what the hub had, and
  a normal sync ends `success` in one run.
- Deletions wait above 20 files and a tenth of the folder, or above 20 files
  below an empty directory (4.3). The numbers are guesses.
- A file that is gone for any reason other than `offload` counts as deleted, at a
  mutable path (15) on a machine that is no keeper. On a keeper it comes back, and counts as lost where
  its content is nowhere else in the folder (4.1).
- On a keeper, the content of a file matters more than its name (4.1).

Known limits:

- A folder needs room on every machine for all of the hub's files, and no setting
  keeps some away.
- A hub that sends a folder on to another machine, and whose index is made anew,
  counts as no keeper until a machine syncs to it again, so its own sync can remove
  its history after `keep_replaced_for`, once the other machine has read its copies.
- History grows on every keeper and in every backup for good. A folder that is
  moved leaves a second copy of each file in the hub's history; a destination
  stores its content once. Freeing it needs a retention command.
- After a hub's index went back, every file changed since becomes a conflict
  pair with the old version under the name.
- A fetched file has no row until the scan at the end of its sync (3.5). When
  the sync is killed before that, or the scan fails, and the file is deleted
  before the next scan, it comes back. So does one that is deleted while the
  same sync still runs.
- An edit is told from damage by its size and time (3.1). An edit that keeps
  both, which only a full scan finds, counts as damage: from a laptop it
  becomes a conflict, and on the hub it goes to history when a machine sends
  the version before.
- Damage that changes the size or the time counts as an edit, such as a file
  that a disk cut short under its old time. The hub's history then does not
  have the good version, so a laptop's old file waits in its history for good
  (3.7). Times are compared exactly, so on a disk that stores them more
  coarsely than the sender's, damage can be missed.
- A dry run of `offload` makes the hub read nothing, so it can list a file as
  freeable whose copy on the hub is damaged under the same size and time. The
  real run keeps it.
- `offload` has the hub read a group of files and then removes them one by one.
  Damage on the hub between the two is not noticed.
- A file that the hub can't read within the time of section 2.1 stays, and so does
  everything `offload` would have asked about after it in the same run.
- Between the hub's answer and the unlink of a waiting file lie the wait for the
  folder lock, five minutes at most, and a read of the laptop's own file. Damage
  on the hub in that time is not noticed, and neither is what a program writes
  between that read and the unlink.
- A hub folder that a file system snapshot took back takes every machine back;
  the newer versions stay in each laptop's history.
- A folder that a deletion or rename empties stays on a machine where a file with
  an ignored name other than `.DS_Store` is left in it. So does one with an empty folder
  in it, also a folder that holds only a `.DS_Store`.
- A machine keeps a folder that became a file elsewhere, and its syncs end `partial`
  until the user moves the old one away. A file that became a folder travels.
- A file added again with the same path and content, on a machine that never
  knew of the deletion, is removed again. Its content stays in the hub's history.
- A file that is deleted while the hub's copy of it is damaged comes back, as the damaged
  version is a later one. Delete it once more.
- When the hub's copy in its history is damaged, the machines that still have the deleted
  file keep it (3.4). Their syncs end `partial`, which holds up `offload` for newer files
  of the folder, and the hub reads its copy again at each one. A full scan
  on the hub takes the content out of its index, and with it the mark. The next sync of
  such a machine sends the file again, and it comes back everywhere. Delete it once more.
- A hub that starts to ignore a name stops listing its files of that name, also those
  that a laptop offloaded on its word. `restore --from` the hub can't bring them and
  `verify` reports them as lost, until the name is off the hub's list and it has scanned
  again. The files stay on its disk.
- A file that vanished from a machine before the two ever agreed on it stays away from
  that machine, also after another one sent it.
- A program that keeps a file open after a sync replaced or removed it, is idle
  for longer than `keep_replaced_for` and writes after the next sync removed the
  old file, loses what it writes (3.7).
- A waiting file that is damaged under the same size and time stays, and
  `status` counts it as overdue. A full scan lists the damage, and it then comes
  back like a late version.
- A late version comes back only after a scan listed it and `keep_replaced_for`
  passed once more, and it reaches the hub with the sync after that. The agent
  scans before it syncs; by hand it takes `squirrel index` first.
- A database that a program writes to while a sync reads it can arrive as an
  older or an unfinished state, and what the program holds in its `-wal`
  doesn't travel (3.6). The first sync after the program closed sends the
  whole database.
- A program that has opened a database and hasn't used it yet can't be noticed.
  A sync that replaces the file at that moment can break the database on that
  machine at the program's next save. The hub keeps the good version, in its
  history once the broken file was synced. Closing the program before a sync by
  hand avoids it.
- A database without a `-wal` or `-journal` file, open in an idle program, is
  replaced. The program's next save ends in an error.
- A transaction that keeps its journal in memory, or has none, leaves no file to
  notice. What it commits while a sync replaces the database goes into the old
  file.
- The hub's own disk has the look of 3.6 only where an original returns (15.2).
  Otherwise a push from a laptop replaces a database that a program on the hub
  has open. A `-journal` that such a program left there can reach a laptop.
- A restore that is killed after it moved the side files of a database and before
  it moved the old database leaves them in the restore history (3.6). Nothing is
  lost: put them back beside the database.
- A program that opens a database with a conflict between the look and the
  rename keeps it at its name, with the rename already recorded. The next scan
  lists it there again.
- A file whose name ends in `-wal` or `-shm` never travels between machines,
  whatever it is, and neither does `trip-journal` beside `trip` (3.6).
- Emptying the hub's `.squirrel-history` by hand ends every mark, and the
  deleted files come back from the machines that still have them.
- `.squirrel-conflicts` stays a reserved name: a file that an earlier version put
  there stays, is not synced, and no command lists it by name.
- A loss on a keeper is noticed by a scan, so one that a sync overwrites before
  the next scan goes unreported.
- A file that vanishes from a keeper while another file has the same content, as
  any empty file among others, is no loss and raises no alarm.
- Two hubs that push to each other still fail at `validateEntryOrigin`.
- An offloaded file whose path was deleted or renamed elsewhere stays listed
  as offloaded, and `restore` brings it back from the hub's history when it is named
  (8). A new path with the same content is named in every report and not fetched.
- A restore on a machine that has not heard of such a deletion brings the file
  back. So can one on a machine whose index forgot its agreements and has not synced
  since (2.4). The next sync removes it again.
- When the hub stored an edit, and the connection stays down until the sync gives
  up, neither the answer to the upload nor the last check arrives. Turning that edit
  back before the next sync counts as holding an old copy, and the sync replaces it.
  The replaced file goes to this machine's `.squirrel-history` (3.3).
- With two hubs that both heard of a deletion, a freed file which was put back on one
  of them and synced here since is left out of a folder restore from that hub until it
  is named.
- One folder in use by an offload, another restore or a sync stops the restore of a
  whole computer before it starts.
- A machine that once received a push is a keeper for good.
- From a destination, a deleted file comes back only to a machine that had it, and
  only by its own name.

## 14. Left out

**A local copy during the fetch.** The fetch could copy a file from another
path of the folder when the laptop has the content there. About 40 lines
(estimate). Without it a folder that moved on another machine is downloaded
again.

## 15. A mode for each path

Sections 3 to 5 describe a **mutable** path: edits and deletions travel. In an
**archive**, a file that exists can't go away. A file that vanishes comes back,
an edit is kept beside the original, and only `squirrel delete` takes a file
from its name. New files travel in both modes.

A scan is the same in both. A local `squirrel index` records an edit and a
missing file at once, as `modified` and `missing`, also without a connection.
It never moves, renames or hides a file, on a laptop or on the hub.

### 15.1 The setting

```toml
[volumes.pictures]
mode = "archive"                            # or "mutable"; there is no default
mutable_names = ["*.xmp", "catalog.lrcat"]  # optional, only with "archive"
```

- **The lines belong to the machine that receives the syncs**, the hub. Every
  machine parses them into `config.Volume`, and an unknown value is a config
  error. A folder without a mode is valid config.
- **A path is archived** when the mode is `archive` and no pattern of
  `mutable_names` matches it. A pattern is one of `path.Match`, compared with
  the file name alone, both folded. Every rule below asks `archived(path)`,
  never the folder. A conflict copy matches a pattern for its ending. It
  matches none for a whole name, and is then an archived file.
- **A pattern that ends in `/` names a folder**, as `"*.lrdata/"` or
  `"previews/"`. Every file below a folder with such a name is mutable, at any
  depth, whatever the file is called. The pattern is compared with the name of
  each folder above the file, by the same rules: `path.Match`, both folded. A
  conflict copy lies in the same folder, so it is mutable too.
- **After a move, each of the two names is judged by its own mode.** A file
  that moves out of an archived place into such a folder, or the other way
  round, loses its old name everywhere and arrives under the new one.
- **A pattern that can match nothing is a config error**, which says what to
  write: an empty one, `/` alone, a `/` anywhere but at the end (`a/b/`,
  `/previews/`), `.` and `..` with and without `/`, a line break, one that
  `path.Match` rejects, and a folder pattern that starts with `.squirrel`, as
  Squirrel keeps those folders for itself.
- **The hub refuses a folder without a mode**, in `beginSession` and in
  `handleFolders` (`requireMode`, status 409): "nas has no mode for pictures.
  Add `mode = "archive"` (a file stays until `squirrel delete`, and an edit is
  kept beside the original) or `mode = "mutable"` (edits and deletions travel)
  under `[volumes.pictures]` in `<config path>` on nas. Its agent reads the
  line without a restart. Nothing was sent or fetched." The laptop prints that
  as the error of this pair. The list is the first request of a sync, so
  nothing is pushed, and `runSync` goes on with the other folders and targets.
- **Without a mode, everything else works**: `index`, `status`, every read,
  `verify`, pushes to backups, `restore`, also from the hub, `offload` on the
  proof it has, and `squirrel delete` on the hub. Refused are a sync of that
  folder between machines and a deletion that a laptop asks for (15.3).
- **The hub's answer carries the setting**, in `FilesResponse.mode` and
  `mutable_names` for a request with `folders`. The laptop acts on it in this
  sync, and stores it for `index` and `status`, which run without a connection:

```sql
CREATE TABLE peer_modes (
    peer_node_id  INTEGER NOT NULL REFERENCES nodes(id),
    volume_id     INTEGER NOT NULL REFERENCES volumes(id),
    archive       INTEGER NOT NULL CHECK (archive IN (0, 1)),
    mutable_names TEXT    NOT NULL,
    PRIMARY KEY (peer_node_id, volume_id)
) STRICT, WITHOUT ROWID;  -- mutable_names has one pattern per line
```

- **Each sync follows the mode of the machine it syncs to.** A laptop needs no
  line. A machine that only receives is the hub of the hub's own sync, and
  needs the hub's lines. Where two machines that a folder syncs to differ, a
  file deleted by hand comes back if the archive one is synced first. If the
  mutable one is first, the laptop passes the deletion on, and the archive one
  moves its file to its history. Nothing is lost either way.
- **Existing configs** need the line on each machine that receives a sync. The
  build adds it to each hub in the guides, the `README.md`,
  `design/reference-setup.md` and `design/testbed.md`.

### 15.2 What changes in 3.1, 3.2 and 4.1, for an archived path

| The hub has ↓ (3.1) | The entry is | Mutable | Archive |
| --- | --- | --- | --- |
| present, `X = A` | an edit | replace | **conflict**. **Replace** only where the entry says `agreed_deleted` |
| present, `X ≠ A` or nothing agreed | an earlier version | behind | **return** or **conflict** where the hub's disk wrote over `Y`. Where it moved: behind while the hub has `Y` somewhere, else **conflict** |

| The laptop has ↓ (3.2) | The hub lists | Mutable | Archive |
| --- | --- | --- | --- |
| missing, agreed `A` or with nothing agreed and `A` in its row, and `A` at no other present path here | the same content | leave; the push proposes the deletion | **take**, as a keeper does (`f.keeper` in `decide`), with a line in the report |
| present, unchanged (`C = A`) | other content `X` | replace (3.3) | replace only when the hub answers that it has `A` and did not write over it, asked with `read` and `not_written_over` before the folder lock, on a keeper too. It has `A` after a deletion or a replacement, which moved it to the history, and says no after an edit on its own disk. Otherwise leave: the push sends `A` |

- **An entry that says `agreed_deleted` replaces.** Its sender deleted the
  file on purpose and put this one at the name (2.3, 15.4). A hub that got the
  deletion has nothing at the path. One that never got it, because it couldn't
  be reached, still has the original, and moves it to its history.
- **The replacement passes on.** For such an entry the hub marks the agreed
  content as deleted right before the new file takes the name, also where the
  original left in an earlier sync. A machine marks the version it had where it
  fetches a later one of an archived file. The mark goes again with the new file
  (2.3), and the machine's own sync to a further hub then says `agreed_deleted`.
- **A replaced version comes back or is kept.** Where 3.1 answers `behind` for
  an archived path, the hub asks how `Y` left that path (`store.WrittenOver`).
  - **`Y` moved** where the volume has another row with it, in any status, which
    the run that took `Y` from the path listed first or listed again, as for a
    rename or a copy in the history. So does a row in a history folder of that
    run, as of `squirrel delete`, `squirrel replace` and a hub which fetched
    from a further one, and a present file under a conflict name of the path with
    the hub's own node name, which is what the return of an original gives.
  - `Y` moved and the hub has it somewhere (`store.ListCopies`): `behind`. It
    has it nowhere, as after the copy in its history was lost: a **conflict**,
    and `Y` is kept beside.
  - Otherwise the hub wrote over `Y`, whatever other copies it has. **`Y`
    returns** where its `X` came about on the hub itself, so an index run listed
    it first at the path or it has no origin on another machine, and `Y` was at
    the path before `X`. While a database is in use: `behind`.
  - Anything else written over is a **conflict**, as a change on the hub that a
    laptop took, once an earlier version has the name again.
- **How an original returns.** `X` moves to a conflict name with the hub's own
  name, `cat (edited on nas, 31 December).jpg`, and `Y` takes the name. The
  answer is `supersede` with `kept_as`, and the sync ends `success`.
  - The move happens when the upload of `Y` has arrived (`placeAt`, `makeWay`).
    A failed upload moves nothing.
  - Right before the move the hub reads the file again. Bytes that changed since
    the index run move beside with their own hash. The bytes of `Y` are
    `already-correct`. Damaged bytes go to the history, and so does a version
    whose content already lies at that conflict name.
  - A database in use stays: the plan answers `behind`, and one that was opened
    since the plan refuses the upload.
  - The hub marks `X` as deleted before the move (2.3). The record of `Y` makes
    that "put back", so the hub's sync to a further hub says `agreed_deleted`,
    and that one replaces `X` too.
  - The order in which the laptops sync makes no difference: the original has
    the name, and each later version lies beside it. A machine which has `X` at
    the name asks for `X`, which moved, and so takes `Y`.
- **A deletion (4.1)** of an archived path is proposed only where the agreed
  content is at another present path of the folder (`GoneFile.Moved`): the file
  was renamed or moved, and the old name goes everywhere. `deletions.Find`
  takes `archived` and drops the others, so none waits (4.3). Marks are passed
  on as before: in an archive only a deletion on purpose writes one. The hub
  doesn't check a deletion against the mode: a passed-on mark and a vanished
  file are the same message, and the laptop knows the mode before it pushes.
  A copy in a `.squirrel-history` folder counts neither here nor for bringing a
  vanished file back.
- **A copy of a copy is named after the original.** `keepUnder` strips a
  conflict label from the name before it adds one, so an edit of
  `cat (edited on ben, 29 December).jpg` is `cat (edited on ben, 30 December).jpg`.
- **After a conflict, the laptop fetches once more** in the same sync, so the
  original has its name again within seconds.
- **An edited database in use isn't sent.** The push leaves out the entry of
  an archived path whose content differs from the agreed one, while the file
  is a database in use (3.6). The report names it: "edited, and not sent while
  it is in use: a program has it open". The sync
  ends `partial`, as after a failed upload, because `offload` reads a success
  as the word that the hub has every file. The first sync after the close
  sends one copy. A database opened after the push isn't renamed after its
  conflict (3.6), and the next sync tries again.
- Damage, a file that no scan of the hub has seen, and two edits of one file
  are as in 3.1.

### 15.3 `squirrel delete` on a laptop

`squirrel delete <volume> <path>... [--dry-run]` on a machine that is no keeper
asks each machine the folder syncs to (`POST /v1/sync/delete`, 2.5).

1. It picks the named files from its own index (`deletions.Named`) and sends
   path and content of each. A present file has to hold that content on its
   disk, and a missing one has to be gone. Any other is left, as changed since
   the index run, and so is an offloaded one.
2. The hub does what `squirrel delete` does there, after the same checks of its
   folder and under the same locks, as one run whose audit entry names the
   calling machine. It deletes each file that still has the content, as for any
   deletion (3.1), and answers what it deleted, and what it left and why.
3. One plain sync to a machine that deleted something takes the files out of
   the laptop's folder, as for every deletion from elsewhere (3.4).

A named file is a row of the laptop, so a folder name never deletes a file
that only the hub has. A missing file goes with the rest, before a sync can
bring it back. Where the hub can't be reached, or its answer is lost, the
laptop removes nothing on the strength of it: the next sync reads the hub's
marks. The command works in a mutable folder too.

### 15.4 A new version of an archived file

`squirrel replace <volume> <path>... [--yes]`, on a machine that syncs to a
hub, puts an edited version, one with the label of a conflict, at the name of
its original. A path names the edited version, the original where one version
lies beside it, or a folder. `sync.PairToReplace` pairs them by the names in the
index, and more than one file is only listed without `--yes`. `sync.Replace`
then works on this machine alone, as one `audit` run with a `delete` audit
entry, under the folder lock. Right before each swap it checks that both files
are as the index says, that neither is a database in use, and that every hub
agreed on the original as it is here, so the content that leaves the name is one
the hub has.

1. The original moves to `.squirrel-history/run-<id>/`.
2. The edited version takes its name, replacing nothing. Where that fails, the
   original moves back.
3. It records the original as deleted with every hub.

One index run and one plain sync carry that on. The entry at the name says
`agreed_deleted`, so the hub takes the content and keeps its original in its
history, and the old name goes away as moved. The machine uploads the content:
the hub copies from another name only to a path where it has no file.

The original in the machine's history waits as any old file does (3.7): for
`keep_replaced_for` from the index run that lists it, and then until the hub has
read its own copy. The run of `replace` takes no row out of the index, so a late
write is told by what the history listed first. A write before the first index
run has listed the file is taken for the original: the file stays in the history,
and each sync warns of it and gives the command that brings it back.

A killed command leaves its run `running`, which the next index run or sync of
the volume ends as `aborted`. Then:

- Killed after step 1, an archive brings the original back. A mutable folder
  sends the deletion.
- Killed after step 2, an index run and a sync send the edited version as an
  edit: an archive keeps it beside the original again, and a mutable folder
  takes it.
- Killed after step 3, an index run and a sync finish. A sync without the index
  run agrees on the original again, and in an archive the one after the next
  index run keeps the edited version beside it.

Where two machines replace one original, the hub keeps the first, and the second
is a conflict, which puts its version beside the name again.

A new version which is no conflict copy takes three steps: `squirrel delete`,
rename it to the name, then an index run and a sync. The file at the name is one
put back at a marked path (2.3), so its entry says `agreed_deleted` as well.

### 15.5 What the user sees

**`squirrel index`** on a laptop names the edited, the missing and the renamed
files of an archived path which a hub agreed on, the first 20 of each and the
number of the rest:

- "Edited: cat.jpg, dog.jpg. The next sync brings the originals back and keeps
  your versions beside them. `squirrel replace` then makes one the archived
  version."
- "Missing: bird.jpg. The next sync brings them back. To delete them for good,
  run `squirrel delete pictures <file>`."
- "Renamed: cat.jpg to kitten.jpg, a.jpg to trips/a.jpg. The next sync takes the
  old names away everywhere."

A file is renamed where it is missing at its agreed path and another present path
of the folder has its content, so it is one that the next sync proposes as moved
(`GoneFile.Moved`), and it isn't among the missing ones. Where several paths have
the content, the line names the one that was listed last, and the first by name
among those.

The lists come from `agreed_files`, the index and `peer_modes`
(`deletions.Changed`), so they stand until a sync has settled the files. A file
for which the sentence would be wrong is left out: one that was never agreed,
so also a new one and a side file (3.6); an offloaded one; an ignored name; one
that any hub which agreed on it has as mutable; a database in use; and on a
machine that receives syncs, every file. A machine without a row in `peer_modes` names the files
without the second sentence. A renamed file whose deletion was sent to the hub
and never answered is not named. The index records each edit and each missing file
at once, without a connection, and moves no file. The agent's index runs name no
file.

**The sync report** lists a file that came back as fetched. A line of its own,
"1 file was missing here and came back: cat.jpg. pictures is an archive on
nas.", is not built. For a conflict of an archived path: "conflict cat.jpg: the
version on nas keeps the name, and this one is kept beside it", the name of this
one, and the `squirrel replace` command that gives it the archived name. For an
original that returned: "cat.jpg was changed on nas itself. The original is back
there, and that version is kept as cat (edited on nas, 31 December).jpg."

A machine which offloaded or removed an original can't send it back. Where the
hub wrote over it, the fetch warns: "cat.jpg was changed on nas itself, and the
version that was offloaded or removed here is no longer at that name there. A
machine that still has it sends it back with its next sync." It gives one line
for several files, with their number. It asks about all of them in one request,
without `read` and with `not_written_over`, and sends none where no such file
differs from the hub's. The agent logs each warning of a scheduled sync.

**`status`** asks `deletions.Find` with the stored setting, so it names no
deletion that an archive won't send. The agent indexes by itself, so `status` and
the dashboard also have one line per folder for the edited and the missing files:

- "3 edited and 1 missing file(s) in this archive, such as cat.jpg: the next
  sync brings the originals back and keeps your edited versions beside them.
  `squirrel index pictures` names them."

It comes from `deletions.Changed`, so it counts what `index` names, and the
traffic light and the exit code stay as they are: the next sync settles these
files. It is absent in a mutable folder, on a machine that hasn't heard the mode,
on one that receives syncs, and for renamed files. The dashboard reads it with its
other counts, in the background.

### 15.6 Stored, sent and deleted

New are the two config keys, the two fields of `FilesResponse`, which the
laptop needs before it decides and pushes, and `peer_modes`. Nothing existing
holds a setting of a hub and a folder: `agreed_files` is per path,
`peer_sync_state` is written by the receiver about its senders, and a run is an
audit trail. `agreed_deleted` exists, and gets one more use (15.2). The request `/v1/sync/delete` and its answer are new
(2.5): a deletion that a person asks for is no part of a sync. The protocol
number goes up once. Deleted: the refusal of `delete` on a machine that is no
keeper. Nothing else goes away.

### 15.7 Cases and known limits

- **The edited file is still open.** A file that is being written fails its
  upload and goes with a later sync. A database in use is held back (15.2).
  Any other file is renamed, and the program writes into the copy or into the
  original that came back: one more copy on every machine with each sync, and
  `index` names it each time. The answer is a pattern in `mutable_names`.
- **Two laptops edit one original:** two copies beside it.
- **One of two hubs can't be reached by `delete`:** the other one deletes, and
  the laptop's sync with it removes the file. The next sync with the first one
  passes the deletion on. A hub that has a later version keeps it, and the
  laptop gets it back from there.
- **The original is offloaded** on another laptop: it stays offloaded, and the
  edited version leaves that laptop's folder with its old name. `squirrel
  restore` of the file brings the old one back, and an index run and a sync then
  replace it with the new one.
- **Two hubs with different modes:** a machine which fetches a replaced file
  from the mutable one marks nothing. Where it syncs to the archive one before
  the machine that replaced does, the archive one keeps both.
- **The same content twice:** one of the two that vanishes counts as moved,
  and its name goes everywhere. Every empty file is such a file.
- **Renamed and changed at once, or moved into another synced folder:** the
  old name comes back, and the new file travels.
- **The mode changes** with each machine's next sync. To mutable: a file that
  is missing then and wasn't brought back yet is deleted everywhere, and the
  copies stay as files. To archive: deletions that waited (4.3) are not sent,
  and their files come back. An edit on the hub from before the change to an
  archive counts as an edit of the archive, so a laptop that was away puts its
  older version back, with the edit beside it.
- **`squirrel replace` against an edit on the hub:** a laptop that runs
  `squirrel replace` before it has synced an edit made on the hub gets a
  conflict. The version from the hub keeps the name, and the report gives the
  command again. The original waits in that laptop's history, and takes the name
  back with the next sync of another machine that has it. Where such a sync
  comes first, the replacement goes through.

Known limits:

- A file that vanished before it was ever agreed stays away, and a version
  edited before then is simply sent.
- The editing laptop has no file at the original's name between the rename
  and the fetch after it. After a cut, that lasts until the next sync.
- **A file changed on the hub's own disk** comes back after an index run on the
  hub, with the next sync of a machine that has the original (15.2). Before the
  run the hub still lists the original.
- **After two changes on the hub's disk**, a machine which took the first one and
  syncs before one with the original puts that change back at the name, and its
  report calls it the original. The original takes the name with the next sync
  of a machine that has it. The hub can't tell the two apart: each is a version
  that its disk wrote over.
- **An edit on the hub which also leaves a copy of the original** under another
  name, as some photo programs do, looks like a rename where one index run lists
  both. The edit then travels, and the original stays in the copy.
- **A file renamed by hand on the hub.** Where the old name stays empty, the
  original comes back to it. A new file written there keeps the name only where
  one index run sees it together with the new name. With an index run in
  between, the original takes the name back, and the new file is kept beside it.
- A copy of a file under a conflict name of it with the hub's own node name,
  however it came to the hub, counts as the version which moved there: an edit
  of the file on the hub to other content is then taken for a move.
- A hub killed after the changed version moved beside, before it was listed
  there: a machine that has that version and syncs before the next index run
  sends it again, and the hub then has it twice.
- `delete` on a laptop says nothing until the hub has read every named file.
- A hub that only ever received a folder has no marker in it, and refuses
  `delete` there and from a laptop until it has indexed the folder once.
- While a database stays open in an archive, the hub gets none of its newer
  versions, and each sync of the folder ends `partial`, which holds up
  `offload` for the folder's newer files. The guide says: close the program,
  or name the file in `mutable_names`. A program that holds no lock between
  its writes and leaves no side file with content is not seen as in use (3.6):
  its database gets one more copy with each sync that finds it changed.
- A disk mounted inside an archive and away leaves its files missing, and the next
  sync takes them into its mount folder.
- A vanished file whose content this machine offloaded under another path stays
  away, as any such take does, and the report says so.
- Where the hub's history copy of a replaced original is damaged, a laptop
  keeps the original and its syncs end `partial` until an index run on the hub.
  The next sync then keeps the original beside the replacement.
- Not built: a line about the modes in `status`, and a warning on the hub about a
  file that was changed on its own disk.
