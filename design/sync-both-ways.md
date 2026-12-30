# Sync in both directions

Status: steps 1 to 4 of section 10 are built, with the documentation of each, and
pieces 1, 2 and 4 of section 15.8. This document is what the build follows.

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
the content counts, once its file was read as well. If none is good, the answer
says what is wrong with one of them, and the hub logs each. The hub's index does
not change: the next full scan there lists the damage.

Without `read` the hub reads no bytes and goes by size and time (`heldOnDisk`,
`sameContent`). `verify` asks that way, and so does a dry run of `offload`
(section 6). A hub that doesn't know the field refuses the request, and then the
laptop keeps its copy. So `read` needs no protocol number of its own.

Reading takes as long as the file is large. So the laptop asks before it takes the
folder lock, and gives the hub the ten minutes of any request plus a second for
each 10 MB. After that, as after any failed request, it keeps its copy, and the
sync goes on. The hub holds no lock while it reads, and stops when the laptop is
gone.

### 2.2 New table `agreed_files` (step 2)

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

### 2.3 New table `deleted_paths` (step 3)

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
  4.1). A laptop writes it in the
  transaction that takes the path's live row out. The hub writes it once the file is
  in its history. After a cut in between, the next deletion finds the content in the
  history and writes the mark then.
- A mark is removed in the transaction that makes a row live at the path
  again (`store.Upsert`, `store.RecordArrival`) or in which the fetch puts a
  file there (3.2). That transaction also sets `deleted = 1` on every
  `agreed_files` row of the path. A file that is back at a marked path was put
  back on purpose, and every peer has to hear that.
- The hub treats a path as deleted only while it has the mark's content
  somewhere in the folder (`store.ListPresentByContent`). Otherwise the path
  counts as never known. A restore is told of every mark, so that it can say
  that the content is gone (section 8).

Why nothing existing serves. `missing` means "this machine's scan found the
file gone". On a keeper that is never a deletion, and it must not spread. A path whose
only rows are `superseded` looks the same after a deletion and after a
replacement whose upload failed. A new value of `files.status` would need a
rebuild of `files` and a review of every query that reads a status.

### 2.4 An index that went back (steps 2 and 3)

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
a file, and refuses when it can't (`deletions.MarkOffload`). An index without that run
forgets as above, at its next sync or its next offload. A sync that forgets adds its own
run to the entry: the index then counts as one that knows, and a copy put back once more
forgets again. Without the entry, the offloaded files would be deleted on every machine
and stay in the hub's history and its backups.
Not noticed: a marker that was copied back together with the index.

This is the guard against agreements that are older than the files. Without
it, a hub that went back would take every machine back, and a laptop that
went back would propose files as deleted that it has offloaded since.

### 2.5 Messages

One protocol number, raised by each step. The hub answers a `begin`, or a
`/v1/sync/files` request with `folders`, that carries another number with an
error. With that, `negotiateProtocol` goes away in step 1. The flat plan and
the last checks of a version inside a session go away in step 2.

| Message | Field | Step | Meaning |
| --- | --- | --- | --- |
| `FilesRequest` | `protocol_version` | 1 | See above. |
| `FilesRequest` | `folders: [{path, known}]` | 1 | Folders to describe, at most 1,000 in a request. `known` is the asker's hash of the folder. Without `folders` the answer lists the whole volume, which `restore` uses. |
| `FilesResponse` without `folders` | `deleted`, `last_received_run`, `last_sent_run` | 4 | Every mark of the volume, each with the size and time of its row, and the numbers of 2.4. |
| `FilesResponse` | `folders: [FolderDigest]` | 1 | One per asked folder, in order: both hashes and the child folders, as `folderDigest` returns them. `files` then holds the hub's present files directly in those asked folders whose shallow hash differs from `known`. |
| `PlanResponse` | disposition `behind` | 1 | 3.1. No upload. |
| `FilesResponse` | `last_sent_run`, `last_received_run` | 2 | 2.4. |
| `IndexEntry` | `agreed` (hex, empty when none) | 2 | The laptop's `agreed_files` row for the path. |
| `IndexEntry` | `agreed_deleted` (bool) | 3 | The same row. |
| `PlanRequest` | `dry_run` | 2 | The hub answers and moves nothing. |
| `PlanResponse` | `conflict` with `kept_as` | 2 | Section 5. `contested` goes away. |
| `HeldRequest` | `read` (bool) | 2 | The hub reads each file in full before it answers (2.1). |
| `FilesResponse` | `deleted: [{path, blake3}]` | 3 | The marks of the listed folders that count (2.3). |
| `PlanRequest` | `deletions: [{path, blake3}]` | 3 | Deletions the laptop proposes or passes on. |
| `PlanResponse` | disposition `deleted`; per deletion `deleted` or `kept` | 3 | 3.1. |
| `PlanResponse` | disposition `ignored` | after 3 | 3.1. No upload. |
| `FilesResponse` | `mode`, `mutable_names` | 15 | The hub's setting for the folder (15.1). |
| `PlanResponse` | `kept_as` on a `supersede` | 15 | Where the hub keeps its own version, after the original returned (15.2). |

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
| marked deleted with `W'` | — | `Y = W'`, or `Y` was here before and the folder still has its content: answer `deleted`. Else take `Y` | `agreed_deleted`: take `Y`. Else as the cell to the left | as the cell to the left | `deleted` |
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
  folders that this left empty. A folder with anything in it stays, also with a hidden
  file, and so does the synced folder itself.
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
  the index and in the backups, and no sync between machines touches them.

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
| missing, never agreed | leave | `X` was here before: leave. Else **take** `X` | `W = C`, or nothing on the disk: record the deletion. Else leave |
| marked deleted with `W'` | agreed as deleted: **take**, it was put back elsewhere. Otherwise stay deleted; the push passes the deletion on (4.1) | **take** `X` | set the agreement to deleted |
| offloaded, tombstoned or lost | record `C` as agreed | leave; it keeps its version | set the agreement to deleted, with `C`. The row stays |

- A path the hub lists neither as a file nor as deleted: nothing. The push
  sends it.
- **Three checks before a take.** The path passes `restorablePath`. The
  machine has no `offloaded` row with content `X` in the folder; if it has,
  the file is not taken and the report names it. The directory has no entry
  with the same folded name (`foldedName`), which also covers a file that the
  index has not listed and a name in another spelling; if it has, the file is
  left and the report names it. No file is hashed for these checks.
- **Recording a take, a replace or a removal** is one transaction: take the
  path's live row out (`store.SupersedeLivePath`), remove or write the mark,
  write the agreement. The fetch writes no present row; the next scan lists
  the file as one that appeared. After the fetch the laptop fills the folder
  hashes (`store.FillUnknownFolderHashes`).
- **A machine without the file hears of its deletion** where it lists the folder. The
  same file, added there later, then counts as put back. A folder that is the same on
  both machines is listed only where this one offloaded an agreed file.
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
- **Damage is left alone.** When the hub lists other content `X` with the
  size and the time of the laptop's own row for `C`, the laptop keeps its
  file, and the push decides (3.1). That goes before the cells "replace". A file that
  is missing here has nothing to keep, so it takes `X`.
- **Missing and never agreed** is a file deleted before the first sync with
  agreements, or one renamed before its first sync. The hub's `X` stays away
  only when the laptop's index has a row for `X` at this path. Otherwise a name
  used once, such as that of a screenshot, would keep out every later file.

### 3.3 Replacing a file on the laptop

1. Fetch `X` to a staging file and check its hash (`restorePlacer`). Unless this
   machine is a keeper, ask the hub whether it has `A` (2.1).
2. Take the folder lock, and stop if the index lists another version by now. Hash
   the file at the path. If it is not `A`, or the file is gone, stop
   and drop the staging file. The next scan lists what is there.
3. Rename the old file to `.squirrel-history/run-<n>/<path>`, and its side
   files after it (3.6). `<n>` is the laptop's sync run, which begins before the
   fetch.
4. Place `X` at the path without replacing (`renameNoReplace`).
5. Record (3.2), and give `X` the permissions of the old file.
6. On a keeper, stop here. Otherwise hash the history copy. If it is `A` and
   the hub answered in step 1 that it has `A`, unlink it and remove the folders
   step 3 made. If not, it stays in history and the report says why. So does a
   database that a program may still have open (3.6). The folder lock is held
   until here, so no scan lists a history copy that is unlinked.

### 3.4 Removing a deleted file on the laptop

1. Unless this machine is a keeper: the hub must have `C` (2.1), for which it reads
   its copy. If not, the file stays at its path, and the report says why.
   After three questions in a row without an answer the fetch gives up, as after three
   failed transfers, and the sync ends `partial`.
2. Hash the file at the path. If it is not `C`, or the file is gone, stop.
   The next scan lists what is there, and 3.2 applies again.
3. Rename the file to `.squirrel-history/run-<n>/<path>`, and its side files
   after it (3.6).
4. Record the deletion (3.2), with `C`.
5. On a keeper, stop here. Otherwise hash the history copy. If it is `C`,
   unlink it. If not, it stays in history and the report names it. So does a
   database that a program may still have open (3.6).
6. Remove the folders that this left empty, as on the hub (3.1). The folder lock is
   held until here.

A cut before the unlink leaves the copy in this machine's history.

The file leaves its path before the index says so. A cut between 3 and 4
leaves a row that says present for a file that is gone. The next scan marks it
`missing`, the push proposes the deletion, and the hub answers `deleted`.

### 3.5 After the push

- An entry answered already correct, or copied on the hub: the laptop records
  `Y` as agreed when the plan answer arrives. An entry that is uploaded: when
  the hub answered the upload, for which it hashed the bytes. So a sync that is
  cut later leaves no agreement behind, and the next edit replaces.
- `behind` and `deleted` for an entry: the laptop records `Y` as agreed. Either ends the
  sync `partial`, also for a deleted file which this sync's fetch had to leave (3.4). The
  hub may have no good copy of it, and `status` and `offload` read a success as the word
  that it has.
- `conflict`: after the upload is verified, the laptop checks `kept_as` with
  `restorablePath`, renames its own file to it, and its side files after it (3.6),
  takes the old row out,
  deletes the agreement of the path and records `Y` as agreed at `kept_as`.
  The next fetch takes the hub's version as a new file. If the name is taken
  on the laptop, the file stays and the next sync repeats the answer. If it is
  taken by the same content, which a cut sync and the fetch after it leave
  behind, the file at the path leaves as in 3.3.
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

The fetch holds the offload lock until it ends, and the folder lock only while
one file gets its place. So a first fetch that takes hours keeps out no scan
and no incoming sync, and another sync of the folder pushes without a fetch.
While a scan or an incoming sync holds the folder, the fetch waits up to five
minutes. Then it stops, the report says so, and the push goes on.
`--dry-run` lists what the fetch would take, replace and remove, and changes
nothing.

### 3.6 A database and its side files

A program that works on a database `X` keeps its newest writes in files beside
it. A sync that changes one of these files alone breaks the database for the
next program that opens it (section 11, number 8).

- **A side file** is a regular file named `X-wal`, `X-shm` or `X-journal` with
  a file `X` beside it: a file `X` on the disk, or a live row at `X` in the
  index of the machine that decides. A file with such a name and nothing beside
  it is an ordinary file.
- **Side files stay on their machine**: a sync between machines neither sends,
  lists, compares, fetches nor removes one, proposes no deletion of one, and a
  push counts as complete without them. `offload` frees none on a machine's
  word, also not where it trusts the last sync, and `restore --from <machine>`
  leaves them out. They stay in the index and go into backups. One function
  decides what a side file is, and each of its callers passes what its machine
  has at `X`. The hub leaves them out of its list as well, so a laptop that
  doesn't have `X` yet takes none.
- **They leave a path together.** Where a sync takes `X` from its path (3.3,
  3.4, the last case of 3.5, and any later command that does), `setAside`
  renames `X` first and then each side file, to the same names in the run's
  history, so the old database still opens there. If a rename fails, what moved
  goes back, `X` last. The rows of the side files leave the index in the
  transaction that records `X`, without a mark: they are no deletions.
- **Nothing is placed beside old side files.** Before a sync places a file at
  `X`, by a take or a replace, it moves each side file that lies beside `X` to
  the run's history and takes its row out. This also clears what a killed sync
  left: `X` gone and its side files still there. A new database beside an old
  `-wal` file is the one state that must never exist, and no order of the
  steps makes it.
- **They get a new name together.** Where a sync gives `X` another name (3.5),
  it renames `X` first and then each side file to that name with its ending.
  After a kill in between, the side files that were left go to the history at
  the next sync, by the rule above, and stay there.
- **A database that a program may still have open is never unlinked.** When
  `X` was set aside with a `-wal` or a `-journal` file that isn't empty, all
  of them stay in the history, and the report says where. Only the program
  knows what such a file holds, and the hub has never read it. Without one,
  `X` is unlinked as in 3.3 and 3.4, with its `-shm` and its empty side files.
- **`X` is still replaced while an unsent `-wal` lies beside it.** What decides
  is the content of `X` alone (3.3, step 2). The old database with its `-wal`
  is kept whole on this machine, so nothing is lost, and the hub gets no file
  that belongs to another database.

What this costs: what a program holds in its `-wal` reaches another machine
only once the program has written it into the database, at a checkpoint or
when it closes. The hub needs nothing new. Side files that reached it before
this rule lie there unlisted.

About 120 lines of code and 220 of tests (guessed). Tests: a side file is
neither sent, listed, fetched nor proposed as a deletion while its database is
there, and `X-wal` without `X` travels as any file; a replace and a removal
move the three side files after `X`, and their rows leave without a mark; a
kill after `X` moved, then a sync: the new `X` has no side file beside it; a
take at a path with an old `-wal` beside it; a conflict renames the side files
with the database; a database with a `-wal` that isn't empty stays in the
history, and one with only `-shm` is unlinked; a failed rename puts all back.
One test with a real database in `-wal` mode (`modernc.org/sqlite`, which the
index uses): a connection stays open on one machine, an edit of the database
arrives there with a sync, the connection writes a row and closes. Afterwards
the database at the path passes `PRAGMA integrity_check` with the other
machine's rows, and the one in the history passes it with the late row.

### 3.7 The old file waits a day

**Planned. It is built when the maintainer has agreed to the disk space it
costs.** 3.6 is built before it and stands without it.

A program can keep a file open that a sync replaces or removes. What it writes
afterwards goes into a file without a name, and is lost when the program
closes (section 11, number 9). So a machine that is no keeper no longer unlinks
at once.

- **Setting aside is all that 3.3, 3.4 and 3.5 do.** Step 6 of 3.3 and step 5
  of 3.4 go, and so does the question of step 1 in 3.3. The question of step 1
  in 3.4 stays: it decides whether the file leaves its name.
- **A waiting file** is a file below `.squirrel-history/` on a machine that is
  no keeper. Nothing new is stored for it: the scan at the end of the sync
  (3.5), which a removal now causes too, lists it there as present, with its
  content, size and time. That row is the **last look**. The scan reads each
  such file once, as the unlink does today.
- **Each sync to a machine settles the waiting files** before it fetches
  (`settleWaiting`), under the folder lock, one file at a time. A file is due
  when its row was first listed at least 24 hours ago (the start of the run in
  `first_seen_run_id`), the file still has the row's size and time, and its bytes hash to the row's content. A file that
  isn't due waits for the next look. A dry run changes nothing and counts them.
- **A late version comes back.** The file was set aside by run `<n>` at
  `<path>`, as its place in the history says, and the row of `<path>` that run
  `<n>` took out has the content it had then. When the file is due with other
  content, a program wrote into it. It moves back into the folder, to its old
  name when that is free, as after a deletion, and otherwise to the first free
  conflict name of section 5, with this machine's name and the day run `<n>`
  began. The next scan lists it, and it reaches the hub like any new file. At
  a marked path that is a file put back on purpose (2.3), so an edit wins over
  the deletion. Both are the same in every mode of a folder.
  `conflictName` moves to `syncproto` for this.
- **An unchanged file is removed once the hub has read it again.** The sync
  asks the hub of this sync whether it has the file's content, with `read`
  (2.1). On "held" or "at another path" it unlinks the file, takes its row out
  and removes the folders this left empty. On any other answer, and on none,
  the file waits. So a laptop removes nothing that the hub hasn't read, and the
  hub reads the bytes that are removed, not those of a day before.
- **A database settles with its side files (3.6).** It is due when each of
  them is. It is a late version when the database has other content, or when a
  side file was listed with other content after its first look. Then all come
  back, side files first and the database last, under names that still belong
  together: `cat (edited on ben, 30 December).db` and
  `cat (edited on ben, 30 December).db-wal`. A kill in between is finished by
  the next sync, which finds the same name. Unchanged, a `-shm` and an empty
  side file are unlinked with their database. A database with a `-wal` or
  `-journal` that isn't empty stays: nothing can tell what it holds.

What the user sees:

- The sync report says for each file "kept in `.squirrel-history` for a day"
  where it says "replaced" or "deleted here" today, and gives the bytes kept.
  `Fetch.Kept` and "the old file stays at" go: every old file stays.
- `status` has one line per folder, from the present rows below
  `.squirrel-history/`: how many files wait, their bytes, and how many were
  listed more than a day ago, which a sync would have settled if it could. So
  a machine whose next sync never comes still names them. A local `index` lists
  them and settles none: that needs the hub.
- The guide says that a deletion or an edit from elsewhere frees no space on
  this machine before the first sync a day later, and that the folder
  `.squirrel-history` may be emptied by hand.

What can't go wrong:

- **An index that went back or was made anew** has no row for the file. The
  next scan lists it, and the day starts again. It can still be removed, since
  that needs only the hub's answer, but never comes back by itself: the row
  that says what it was is gone.
- **A sync killed after a rename** leaves a file in the history that no row
  lists. The next scan lists it.
- **A history that a person emptied** leaves rows without files. The next scan
  marks them missing, and nothing is proposed, because nothing below a
  reserved folder is ever agreed.
- **A laptop that becomes a hub** settles nothing from then on. Its waiting
  files are history like any other, and go to its backups (section 12,
  number 3).
- **Two hubs.** A file that one of them lacks waits until a sync to the other.

About 170 lines of code, 70 lines less in `sync/fetch_replace.go`, and 260
lines of tests (guessed). Tests: a file stays after a replace, a removal and a
dropped conflict; it is unlinked by the first sync a day later and by none
before; the hub is asked with `read` and a "not held" keeps the file; a file
whose size or time changed waits for the next look; a late version comes back
beside a replaced file and at the name of a deleted one, and reaches the hub;
a keeper settles nothing; with an index made anew a file that the hub has is
still removed, and none comes back;
a killed sync; an emptied history; the lines of the report and of `status`.
One test keeps a file open for appending through a sync that replaces it,
writes a line, closes, and finds the line on the hub two syncs later. One test
does the same with the `-wal` database of 3.6 and finds the pair with the late
row under its new names.

## 4. Deletions

### 4.1 What a laptop proposes

A deletion of a path, with the agreed content as `W`, when all of this holds:

- the live row is `missing`,
- the path is agreed with this hub as present,
- the path is mutable, or its agreed content is at another present path of the
  folder (15.2),
- this machine is no keeper,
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

A file that vanishes from a keeper comes back with the next sync from a
machine that has it. Its row is `missing` after the keeper's next scan. Where
its content is at no other present path of the folder, reserved folders aside,
it counts as **lost**, and the scan says so: in the output of `index` or `sync`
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
| A file a scan could not read | `index.finalizeMissing` marks nothing unless the whole walk was clean. |
| A folder that moved | It is deletions at the old paths and new files at the new ones. The hub copies content it has. |
| A file gone from a keeper | 4.1. |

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
sender's (`nodeNameRE` allows letters, digits, `_` and `-`). The date is the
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

| Proof | Read in | Steps 1 to 4 |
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
push proves is what it proves today.

Removing a replaced or deleted file (3.3, 3.4) is a new way for a file to
leave a disk. It is not `offload` and reads none of its proof. It unlinks one
file whose bytes hashed to a version that the hub has just read (2.1), which is
more than `offload` asks for. A keeper never does it.

The fetch takes the offload lock (`store.LockOffload`), as `restoreInto`
does, until it ends. For each file that gets its place it also takes the
folder lock (`store.LockVolume`), which a scan and an incoming sync take. The
open run of the sync keeps `offload` out until the push has ended
(`store.BeginOffloadRunIfClear`).

## 7. When things go wrong

| Event | What happens |
| --- | --- |
| Cut during the fetch | Each file is placed with one rename. A staging file may stay behind, as with `restore`. A cut in 3.3 or 3.4 leaves at most a spare copy in `.squirrel-history`. A file placed without its record is listed by the next scan and agreed by the next fetch. |
| Cut during the push | As today: the hub ends the session (`endSession`) and keeps what arrived. The next fetch finds equal hashes and writes the agreements (3.2). |
| Cut after the hub accepted a deletion | The laptop proposes it again. The hub answers `deleted`. |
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
`squirrel restore --from <machine>` makes (`RestoreFromNode`). Step 1 in
section 10 says exactly how.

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
  failure brings back nothing that was ever deleted from it. A restore without a
  path, or of `.`, takes none.
- A machine that never had the file has no mark that a file at the path would end
  (2.3). So before the restore places such a file, it sets the agreement of the
  path to deleted, for the machine asked and for each that the folder syncs to.
  The next fetch then leaves the file, and the push puts it back. A restore with
  `--to` or `--dry-run` writes nothing.
- A sync forgets those agreements when an index went back (2.4). So the restore
  refuses the deleted files, and with them the whole run, where the numbers in the
  answer say so: the machine has to sync first.

Earlier versions of an edited file are not covered: they are in the hub's
`.squirrel-history` and in its backups (section 12, number 3).

## 9. What goes away

Measured with `wc -l` and a count of function lines. All of it in step 2.

| Part | Lines |
| --- | --- |
| `squirrel conflicts` and `squirrel conflicts resolve` (`cmd/squirrel/conflicts.go`, `conflicts_resolve.go`, `conflicts_test.go`) | 367 |
| The block on a path after a conflict: `store/contested_paths.go` and its test, the table, `agent/contested_test.go` | 571 |
| In `agent/sync.go` and `agent/way.go`: `dispositionForExisting`, `replacesOwnDelivery`, `heldBefore`, `contestedRefusal`, `collectContested`, `preStageConflicts`, `keepAsConflict`, `conflictRowForPreStage`, `keepAside` | 170 |
| In `sync/node.go`: `recordContestedLocally`, `raiseContestedMarker`, `decodeHexOrNil` | 36 |
| Protocol versions 1 to 4, the flat plan | about 140 (estimate) |
| The word "contested" in about a dozen more files | about 100 (estimate) |

About 1,400 lines. `preMoveSupersedes`, `rehashSource` and
`downgradeToConflict` stay: they are the hash of 3.1. `moveAside` keeps only
its first case, a file that no row lists.

The table `contested_paths` is dropped. `.squirrel-conflicts` stays a reserved
name, so the files in it stay where they are and are not synced. The step's
documentation says to resolve open conflicts before the update, and where the
files of earlier ones are.

The rule that a folder goes in one direction is not code. It is the refusal in
`validateEntryOrigin` and two statements in the user documentation.
`validateEntryOrigin` stays: a fetched file gets its origin from the scan
that lists it, so no entry names the receiver as origin.

## 10. The build

The order is: new files, edits, deletions, restore from history,
documentation. Fetching is how step 1 works. The other cut, a hub that pushes
back, needs the hub to reach a laptop that has no listener.

Line counts are estimates. Each step raises the protocol number and corrects
the reference pages that the golden tests check and every sentence of the
documentation that it makes false.

### Step 1: new files reach every machine

**The fetch**, in `sync/fetch.go` (new, about 280 lines), called from
`SyncNode` for a sync to a machine, after the local run began and before
`begin`:

1. Walk. Ask `/v1/sync/files` for the root folder, then for the next depth,
   until nothing is queued. For each child folder in an answer: skip it when
   its name is reserved (`isReservedFolderPath`), or when the laptop has the
   folder and its stored deep hash equals the child's. Queue every other
   child with its `known` hash. A listed file is new when the index has no row
   of any status at its path. If there is none, the fetch is done.
2. Take `store.LockOffload` until the fetch ends. If it is held, stop. The walk
   comes first because the agent starts the syncs of one folder to several
   machines at the same moment: each would give up the fetch while another one
   only reads. A second fetch or a restore beside it would clear away its
   staging files.
3. For each new file: look at the index again, make the three checks of 3.2
   and take the file: `/v1/sync/fetch` by content, stage, check the hash. Take
   `store.LockVolume`, look at the index once more, place the file with the
   hub's modification time (`restorePlacer`), and let go.
4. Write nothing into the index. After the sync's run has ended, scan (3.5).

A file with an ignored name is never fetched (3.1). A Mac writes a `.DS_Store` into
each folder it shows, so every machine would otherwise get another one's.

The third check looks at every folder above the file too. A folder in another
spelling, a link and a file in the place of a folder keep the file away,
because `restorePlacer` writes through a link and into a folder of any
spelling.

Failures and `--dry-run` are as in 3.5.

**The hub**, in `agent/fetch.go` (+80) and `store` (+60): `handleFiles` with
`folders` answers from the index without a session, with the digest of each
folder and the present files directly in it. It refuses while the folder has
lost its marker (`requireFolder`), as the mount point of a disk that is away
has. One new query, the `known` hash; `store.ListHistoryByPath` answers
whether a path has a row, and whether it had a content before.

**`behind`**, in `agent/sync.go` (+25) and `sync/node.go` (+30): where
`dispositionForExisting` answers conflict today and the entry's content was
at the path before (3.1), `classify` answers `behind`. So it does where such
an entry would move a listed file out of its way, and not where the hub's file
is damaged (3.1). Every other answer is
today's, so a machine that turns back its own file still replaces it, as long
as its syncs end `success`. Below a sync that ended `partial` the hub does not
know the file as that machine's own (`replacesOwnDelivery`), and the machine is
told `behind`. The
laptop uploads nothing for the entry, names it in the report and closes the
run as `partial`. Without this, an old copy on a second machine would take
the name from a newer edit.

Also `syncproto/syncproto.go` (+40) and `cmd/squirrel/sync.go` (+20, the
report). Step 1 corrects the two statements that a folder goes in one
direction.

**Tests** (about 450): a new file is taken; a path with a `missing`,
`offloaded` or `superseded` row is not; offloaded content is not taken; a
name in another spelling is left; a wrong hash is refused; a path outside the
folder is refused; a failed fetch does not stop the push; the fetch adds no
run and changes no row of `files` or `destination_run_ids`; a fetched file that
is deleted or renamed after the sync stays away; a scan fits into a fetch; the
gate test of section 6; an old copy gets `behind` and the hub keeps the newer
edit, or the folder that took the file's place; a damaged hub file is replaced;
a machine that turns back its own file replaces it.

**Real programs:** a hub agent on `127.0.0.1` and two machines without a
listener, each with its own `HOME` and `--config`, in a temporary folder. One
adds `cat.jpg` and syncs, the other adds `dog.jpg` and syncs, the first syncs
again: both have both. Scan and sync again: every push ends `success`. Delete
`cat.jpg` on one machine, scan, sync: it does not come back. The machine
that added `dog.jpg` edits it and syncs, the other scans and syncs:
`partial`, `behind`, and the hub has the edit.

**What a user sees with only step 1.** New files arrive everywhere. Edits and
deletions do not travel. A machine with an old copy of a file that was edited
elsewhere keeps the old copy. Each of its syncs ends `partial` and names the
file, and `offload` refuses there for lack of a successful push, until step 2
is merged or the user copies the new version over by hand. The hub counts such a
sync as unfinished, as today: its own pushes to a destination claim nothing of
what that machine sent last.

Two machines that both edit a file still end in today's conflict with a blocked
path. So does an edit on a machine that got the file by a fetch: the hub's
version came from another machine, and today's rule (`dispositionForExisting`)
lets only the sender replace it. The edit gets the name, the version before is
kept as the conflict copy, and the machine that made the file ends `partial`.
Step 2 replaces that rule. A folder needs room on every machine for all of the
hub's files, and no setting keeps some away.

**Safe alone.** It writes nothing into the index, replaces no file and
removes none. A path that has any row is left alone, and the scan at the end
of the sync gives each fetched file its row. So no file comes back on the
machine that deleted it, apart from the limit in section 13. A file that was
deleted on one machine before is still on the hub, as today, and reaches the other machines as a new file. The
hub's sync to a machine that only receives fetches too.

### Step 2: edits

- Migration and `store/agreed_files.go` (about 150).
- `agent/sync.go`: the rules of 3.1 replace the rules of section 9 (about
  +200, −420), in `agent/versions.go`. `agent/conflictname.go` (new, about 80).
- `sync/node.go` (+120): `agreed` in entries, the answers of 3.5.
- `sync/fetch.go` (+220): 2.4, the agreements of 3.2, replacing (3.3), the
  order "replace, then take", and damage left alone (3.2).
- The removals of section 9.
- Tests (about 750): every cell of 3.1 and 3.2 that has no deletion; A, B,
  A, B on one path; a turn back on purpose is a conflict; an edit on the hub
  that it has not scanned; each conflict name case; a cut at each numbered
  step of 3.3; a cut push and the agreement after the next fetch, with and
  without another edit in between; both cases of 2.4; a keeper unlinks
  nothing.
- Real programs: both machines have `plan.txt`. One edits it and syncs, the
  other syncs and has the edit. Both edit it, both sync twice: both have
  `plan.txt` and `plan (edited on …).txt` with the same two contents.

Sync all machines before the update. Nothing is agreed after it, so an edit
that was not pushed yet becomes a conflict file.

Safe alone: deletions do not travel. Nothing is unlinked except a version
that the hub has.

### Step 3: deletions

- Migration and `store/deleted_paths.go` (about 110). `store.Upsert` and
  `store.RecordArrival` remove the mark and set the agreements (+25).
- `agent/sync.go` (+130): deletion entries, the `deleted` answers.
  `agent/fetch.go` (+40): the `deleted` list.
- `sync/node.go` (+170): what is proposed and passed on (4.1), what waits
  (4.3). `sync/fetch.go` (+110): removing (3.4), recording a deletion.
- `cmd/squirrel/sync.go` (+25): `--confirm-deletions`. `status` and the
  dashboard (+60): deletions that wait.
- `design/positioning.md`: "never propagates a delete" becomes false here.
- Tests (about 650): every cell of 3.1 and 3.2 with a deletion; each row of
  4.2; both cases of 4.3; a keeper proposes nothing; an old copy of a file
  that was edited and then deleted; a file put back, with the first deletion
  not yet passed on everywhere; two hubs; an edit that the laptop has not
  scanned; a cut between steps 3 and 4 of 3.4; the hub without its history
  copy.
- Real programs: delete `cat.jpg` on one machine, scan, sync, sync the other:
  it is gone on both and in the hub's `.squirrel-history`. Delete thirty files
  of a hundred: the sync waits; `--confirm-deletions` sends them.

### Step 4: restore from the hub's history

A machine that had the deleted file restores it by its own mark, one that never had
it from the hub's `deleted` list (section 8). Scenario: restore the deleted
`cat.jpg` on one machine, sync both: both have it again.

### Step 5: documentation

The guide for syncing between machines and the overview are rewritten.
`design/reference-setup.md` and `design/ux-principles.md` are amended. About
350 lines of text.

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

## 12. For the maintainer to decide

Nothing here stops the build. It follows option a of each unless told
otherwise.

1. **A replaced version on a machine that is no keeper.** Step 2 may not be
   merged before this is answered.
   - **a.** Unlink it once the hub has it (3.3). The hub's history is then
     the only place with old versions.
   - **b.** Keep it in that machine's `.squirrel-history`. About 40 lines
     less (estimate). Every received edit then costs the old file's size on
     every machine, and nothing frees it.

2. **A file deleted on a keeper comes back.** Answered: **a**, with the loss
   reported and a command that deletes on the keeper.
   - **a.** As designed (4.1). A keeper cannot keep a copy of a file that is
     already gone from it, so the design calls it a loss. Deletions are made
     on a machine that is no keeper, or with `squirrel delete`.
   - **b.** A keeper proposes deletions too. About 10 lines less (estimate).
     A broken disk on the hub then deletes files on every machine, and no
     machine keeps a copy for a hub that has none.

3. **The backup and a deleted file.** Decided: the hub's history goes to the
   backups. A push to a destination sends, after the files of the folder, one
   file for each content in `.squirrel-history/run-…/` that the destination
   has no copy of (`historyToSend`). So every version the hub ever received is
   in its backups after their next push. The backup grows with every old
   version, and nothing empties it.
   - An encrypted destination stores the content. A mirror writes the file at
     the path it has in the folder. The name guard lets a push move only the
     history names it writes, and only into its own run's history.
   - The history adds nothing to the durability vector, and `offload` still
     wants a push that started with the file in the folder.
   - `status` counts a content that only the history has as missing on a
     destination without a copy. A history file that is gone or changed is
     named in a warning and left out.
   - An encrypted destination that lacks the pack or object of a version
     refuses the push, as for a file of the folder.
   - `restore` of a named path whose versions were all replaced takes the last
     one, as an index installed from a snapshot has no marks.
   - Manifest segments and receipts list the delta, so they don't name the
     history. A recovery without any index snapshot doesn't find these files by
     name.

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
  have the good version, so a laptop keeps its own in history (3.3, last
  step). Times are compared exactly, so on a disk that stores them more
  coarsely than the sender's, damage can be missed.
- A dry run of `offload` makes the hub read nothing, so it can list a file as
  freeable whose copy on the hub is damaged under the same size and time. The
  real run keeps it.
- `offload` has the hub read a group of files and then removes them one by one.
  Damage on the hub between the two is not noticed.
- A file that the hub can't read within the time of section 2.1 stays, and so does
  everything `offload` would have asked about after it in the same run.
- Between the hub's answer and the unlink on the laptop lie the wait for the folder
  lock, five minutes at most, and two reads of the laptop's own file. Damage on the
  hub in that time is not noticed.
- A hub folder that a file system snapshot took back takes every machine back;
  the newer versions stay in each laptop's history.
- A folder that a deletion or rename empties stays on a machine where a file with
  an ignored name is left in it.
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
- A sync that is killed between steps 3 and 5 of 3.4 leaves the file in the
  `.squirrel-history` of that machine, and nothing removes it there before 3.7.
- What a program writes into a file after a sync replaced or removed it is lost
  until 3.7 is built. With 3.7, a program that is idle for more than a day and
  writes then still loses it.
- A database that a program writes to while a sync reads it can arrive as an
  older or an unfinished state, and what the program holds in its side files
  doesn't travel (3.6). The first sync after the program closed sends the
  whole database.
- A database that was set aside with a `-wal` or `-journal` file that isn't
  empty stays in the `.squirrel-history` of its machine for good (3.6).
- A file named like a side file of a file beside it, such as `trip-journal`
  beside `trip`, stays on its machine (3.6).
- Emptying the hub's `.squirrel-history` by hand ends every mark, and the
  deleted files come back from the machines that still have them.
- A file in `.squirrel-conflicts` from before step 2 stays there; no command
  lists it by name (section 9).
- A loss on a keeper is noticed by a scan, so one that a sync overwrites before
  the next scan goes unreported.
- A file that vanishes from a keeper while another file has the same content, as
  any empty file among others, is no loss and raises no alarm.
- Two hubs that push to each other still fail at `validateEntryOrigin`.
- An offloaded file whose path was deleted or renamed elsewhere stays listed
  as offloaded, and `restore` brings it back from the hub's history. A new path with the same content is named in every report and
  not fetched.
- A machine that once received a push is a keeper for good.
- A folder that is gone from the hub comes back by its name. One that is only
  deleted on a laptop whose sync has not run yet is still on the hub: name each
  file, or sync first and then name the folder.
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
an edit is kept beside the original, and only `squirrel delete` and
`squirrel replace` take a file from its name. New files travel in both modes.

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
  `mutable_names` matches its file name. A pattern is one of `path.Match`,
  compared with the file name alone, both folded. One with a `/`, and one that
  `path.Match` rejects, is a config error. Every rule below asks
  `archived(path)`, never the folder. A conflict copy matches a pattern for
  its ending. It matches none for a whole name, and is then an archived file.
  After a rename, each of the two names is judged by its own mode.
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
  proof it has, and `squirrel delete` on the hub. Refused is only a sync of
  that folder between machines, and the two commands that are such syncs.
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

- **Two machines can't disagree.** A sync stores the answer and is then
  refused where it differs from this machine's own lines for the folder, or
  from the row of another machine that the folder syncs to: "pictures is an
  archive on nas and mutable on nas2. No sync of it to either until both say
  the same." So a laptop needs no line. A machine that only receives is the
  hub of the hub's own sync, and must have the hub's lines.
- **Existing configs** need the line on each machine that receives a sync. The
  build adds it to each hub in the guides, the `README.md`,
  `design/reference-setup.md` and `design/testbed.md`.

### 15.2 What changes in 3.1, 3.2 and 4.1, for an archived path

| The hub has ↓ (3.1) | The entry is | Mutable | Archive |
| --- | --- | --- | --- |
| present, `X = A` | an edit | replace | **conflict**. **Replace** only where the entry says `agreed_deleted` |
| present, `X ≠ A` or nothing agreed | an earlier version | behind | behind while the hub has `Y` at a present path, history included. Otherwise **the original returns** |

| The laptop has ↓ (3.2) | The hub lists | Mutable | Archive |
| --- | --- | --- | --- |
| missing, agreed `A`, and `A` at no other present path here | the same content | leave; the push proposes the deletion | **take**, as a keeper does (`f.keeper` in `decide`), with a line in the report |
| present, unchanged (`C = A`) | other content `X` | replace (3.3) | replace only when the hub answers that it has `A`, asked with `read` before the folder lock, on a keeper too. The hub has `A`, in its history, after a `replace` and not after an edit on its own disk. Otherwise leave: the push sends `A` |

- **An entry that says `agreed_deleted` replaces.** Its sender deleted the
  file on purpose and put this one at the name (2.3, 15.4). A hub that got the
  deletion has nothing at the path. One that never got it, because it couldn't
  be reached, still has the original, and moves it to its history.
- **A deletion (4.1)** of an archived path is proposed only where the agreed
  content is at another present path of the folder (`GoneFile.Moved`): the file
  was renamed or moved, and the old name goes everywhere. `deletions.Find`
  takes `archived` and drops the others, so none waits (4.3). Marks are passed
  on as before: in an archive only a deletion on purpose writes one. The hub
  doesn't check a deletion against the mode: a passed-on mark and a vanished
  file are the same message, and the laptop knows the mode before it pushes.
- **The original returns.** The sender has the version that was at the path
  before, and the hub has that content nowhere: its file was changed on its
  own disk. The hub renames its file to the first free conflict name with its
  own node name (`moveBeside`: `unlistAndMove`, then `RecordArrival` there),
  answers `supersede` with that name in `kept_as`, and takes `Y`. Every
  machine gets the hub's version as a new file. Until a machine sends the
  original, the hub's version keeps the name.
- **A copy of a copy is named after the original.** `keepUnder` strips a
  conflict label from the name before it adds one, so an edit of
  `cat (edited on ben, 29 December).jpg` is `cat (edited on ben, 30 December).jpg`.
- **After a conflict, the laptop fetches once more** in the same sync, so the
  original has its name again within seconds.
- **An edited database in use isn't sent.** The push leaves out the entry of
  an archived path whose content differs from the agreed one, while the file
  is a database in use (3.6). The report says: "catalog.db was edited, and a
  program has it open. It is sent once the program has closed it." The sync
  ends `partial`, as after a failed upload, because `offload` reads a success
  as the word that the hub has every file. The first sync after the close
  sends one copy. A database opened after the push isn't renamed after its
  conflict (3.6), and the next sync tries again.
- Damage, a file that no scan of the hub has seen, and two edits of one file
  are as in 3.1.

### 15.3 `squirrel delete` on a laptop

`squirrel delete <volume> <path>... [--dry-run]` no longer refuses on a machine
that is no keeper. It needs no new message.

1. It syncs the folder as usual, to each machine the folder syncs to. Each
   named file that is agreed with that machine in the content the index has
   goes into the plan as a deletion (`Options.Delete`, in `collectDeletions`),
   and its agreement stays as it is. A present file also has to hold that
   content on the disk. A missing file goes too: the fetch of an archive would
   otherwise bring it back before the command could delete it. Any other named
   file is left, with the reason: never synced, changed since, or offloaded.
2. The hub does what it does with any deletion (3.1): it reads its copy, moves
   it to the history and writes the mark.
3. The command syncs once more. The fetch finds the path deleted and the file
   unchanged, and removes it (3.4), after the hub has read its copy again.

A named file is a row of the laptop, so a folder name never deletes a file
that only the hub has. Naming a file also ends its wait as one of many
deletions. The first sync ends `partial` where the hub deleted a file that is
still here, as the hub then lacks it. If the hub can't be reached, nothing
changes anywhere.
After a cut, the next sync does step 3, and so it does for a database that was
in use (3.6). The command works in a mutable folder too.

### 15.4 `squirrel replace`

`squirrel replace <volume> <path>... [--dry-run] [--yes]` makes a new version
the archived one. The alternative name is `squirrel accept`. It runs on a
machine that is no keeper, and a keeper says so. It adds no message.

1. It indexes and syncs the folder, so an edit in place now lies beside its
   original, under a conflict name (15.2). With `--dry-run` it only indexes.
2. It pairs each named file with what it replaces:
   - a file whose name is a conflict name (section 5) of a path in its folder
     replaces that path, which has a present file or a mark (2.3). The
     function that strips the label (15.2) lives in `syncproto` for this;
   - a file with exactly one such copy beside it is replaced by the copy. With
     more copies it is left: "name the version you want".
   A folder name takes every pair below it. A pair whose original is offloaded
   here is left: "restore it first, or run this where the file is". So is a
   pair with a database in use (3.6): "a program has it open".
3. It prints each pair, and stops with more than one pair and without `--yes`.
   With `--dry-run` it stops too, and a file edited in place has its line of
   15.5.
4. It deletes each original that is present, as 15.3 does: the hub reads its
   copy, moves it to its history and writes the mark, and the fetch after it
   removes the file here (3.4).
5. Under the folder lock (`waitForFolder`) it renames each copy to the
   original's name where that name is free and marked, replacing nothing
   (`renameInFolder`). Any other pair is left, with the reason of step 4.
6. It indexes and syncs. The file at the original's name is a file put back at
   a marked path (2.3), so its entry says `agreed_deleted`, and the hub takes
   it. The copy's old name is deleted as moved, and the hub copies the content
   from it (3.1), so nothing is uploaded twice.
7. Every other machine follows with its next sync. One that got the deletion
   takes the new file at the free name. One that still has the original
   replaces it, because the hub has the original in its history (15.2, 3.3).
   Both remove the copy's name (3.4).

So the original leaves a machine only after the hub has read its own copy in
full (3.4, 3.3). If the hub can't be reached in step 4, nothing changes. A cut
or a kill after the deletion leaves the copy under its conflict name and the
original in the hub's history, and no sync brings the original back, because
it was deleted on purpose. The command finishes when it runs again, and
`squirrel restore` gets the original from the hub's history (section 8). A
kill after step 5 is finished by any index run and sync. The command also
works on a conflict copy in a mutable folder.

### 15.5 What the user sees

**`squirrel index`**, the agent's index run and the scan after a sync name each
edited and each missing file of an archived path, the first ten and then "and N
more". One function makes the lines, from the rows whose status the run
changed, `agreed_files` and `peer_modes`:

| The file | On a laptop | On a machine that receives syncs |
| --- | --- | --- |
| edited, and agreed with a hub | "cat.jpg was edited. The next sync brings the original back and keeps your version beside it. `squirrel replace pictures cat.jpg` makes yours the archived version." | "cat.jpg was changed on this disk. No other machine takes this version in place of the original. A machine that has the original brings it back, and this version is then kept beside it." |
| missing, agreed, content at no other present path | "cat.jpg is missing. The next sync brings it back. `squirrel delete pictures cat.jpg` deletes it everywhere." | the warning about lost files (4.1), as today |
| edited or missing, never agreed | "cat.jpg was edited." or "cat.jpg is missing." | the same |

A machine without a row in `peer_modes` and without a line of its own says only
the last row, for every file. An edited database in use gets the line of 15.2.
A missing file whose content is at another present path, an offloaded file and
a file under `mutable_names` are counted as today. Ignored names and side files
(3.6) are never named.

**The sync report** says for a file that came back: "1 file was missing here
and came back: cat.jpg. pictures is an archive on nas." For an edit, with the
command: "cat.jpg was edited here. The original keeps its name, and your
version is kept as …". For a returned original: "nas had changed cat.jpg on
its own disk. The original is back, and that version is kept as …".

**`status`** asks `deletions.Find` with the stored setting, so it names no
deletion that an archive won't send. It gets no line of its own.

### 15.6 Stored, sent and deleted

New are the two config keys, the two fields of `FilesResponse`, which the
laptop needs before it decides and pushes, and `peer_modes`. Nothing existing
holds a setting of a hub and a folder: `agreed_files` is per path,
`peer_sync_state` is written by the receiver about its senders, and a run is an
audit trail. `kept_as` on a `supersede` and `agreed_deleted` exist, and each
gets one more use (15.2). The protocol number goes up once. Deleted: the
refusal of `delete` on a machine that is no keeper. Nothing else goes away.

### 15.7 Cases and known limits

- **The edited file is still open.** A file that is being written fails its
  upload and goes with a later sync. A database in use is held back (15.2).
  Any other file is renamed, and the program writes into the copy or into the
  original that came back: one more copy on every machine with each sync, and
  `index` names it each time. The answer is a pattern in `mutable_names`.
- **Two laptops edit one original:** two copies beside it. **Two archive
  different versions:** the later command first takes the other laptop's
  version as the original (3.3) and then replaces it. So the later command
  wins, and the hub's history has the original and the other version.
- **The original is offloaded** on another laptop: its row stays (3.2), and
  the copy's name is removed, so that machine has neither file until `restore`.
- **The same content twice:** one of the two that vanishes counts as moved,
  and its name goes everywhere. Every empty file is such a file. An edit on
  the hub's disk of one of the two travels: the hub still has the content.
- **Renamed and changed at once, or moved into another synced folder:** the
  old name comes back, and the new file travels.
- **The mode changes** with each machine's next sync. To mutable: a file that
  is missing then and wasn't brought back yet is deleted everywhere, and the
  copies stay as files. To archive: deletions that waited (4.3) are not sent,
  and their files come back.

Known limits:

- A file that vanished before it was ever agreed stays away, and a version
  edited before then is simply sent.
- The editing laptop has no file at the original's name between the rename
  and the fetch after it. After a cut, that lasts until the next sync.
- An edit on the hub's own disk destroys the original there. If no other
  machine has it, as after an `offload`, only the hub's backups do. The index
  run on the hub says so (15.5), and a new laptop takes the edited version.
- `replace` of a file edited in place downloads the original once more, and
  deletes it a moment later. Every other machine downloads the new version
  although it has it as the copy (section 14).
- A copy that got another name is an ordinary file, which `replace` skips.
- While a database stays open in an archive, the hub gets none of its newer
  versions, and each sync of the folder ends `partial`, which holds up
  `offload` for the folder's newer files. The guide says: close the program,
  or name the file in `mutable_names`. A program that holds no lock between
  its writes and leaves no side file with content is not seen as in use (3.6):
  its database gets one more copy with each sync that finds it changed.
- A program's folder whose files share no name can't be mutable inside an
  archive. It needs a folder of its own.
- A disk mounted inside an archive and away leaves its files missing, and the next
  sync takes them into its mount folder.
- A vanished file whose content this machine offloaded under another path stays
  away, as any such take does, and the report says so.
- Where the hub's history copy of an original is damaged, a laptop keeps the
  original and its syncs end `partial` until a full scan on the hub.
- A machine that receives the folder from two hubs can take a version that
  one of them replaced for an edit on its own disk. Both versions are kept.

### 15.8 The build

Sizes are guesses, in lines of code and of tests. Each piece needs those above
it, 5 needs 4, and each from 4 on can be left out.

| Piece | Code | Tests |
| --- | --- | --- |
| 1. The setting: config, the refusal, the answer, `peer_modes`, `archived`, the two comparisons. `mutable_names` is 30 and 50 of it | 135 | 200 |
| 2. Deletions: only moved files are proposed, a vanished one comes back, `status` | 45 | 120 |
| 3. Edits: conflict, `agreed_deleted`, the question before a replace, the original returns, the name of a copy, the second fetch, a database in use (15 and 30) | 125 | 270 |
| 4. `squirrel delete` on a laptop | 85 | 120 |
| 5. `squirrel replace` | 75 | 140 |
| 6. The lines of `index` and of the sync report | 90 | 120 |
| Left out: a line in `status` | 60 | 80 |
| Left out: the alarm for a file changed on the hub's disk | 35 | 60 |
| Left out: patterns for folders in `mutable_names` (25, 40), `index` lines for renamed files (20, 25), `replace` of an edit in place without the download (10, 30) | 55 | 95 |

Pieces 1 to 6 are about 555 lines of code and 970 of tests, and about 130
lines of documentation: the guide for syncing, both reference pages,
`design/reference-setup.md`, `design/ux-principles.md`, `design/positioning.md`.

Tests, by piece:

1. A folder without a mode is refused at `begin` and at the list, and another
   folder of the same sync goes on; `index`, `status`, `restore --from` and a
   push to a backup work without one; a bad mode and a bad pattern; an own
   line or a second hub that differs; a pattern for an ending and one for a
   whole name, each with a conflict copy.
2. A vanished file comes back and is deleted nowhere; a renamed file loses its
   old name everywhere; thirty vanished files wait for nothing; a mark from
   `delete` passes through a laptop to a second hub; an index run in an
   archive moves and renames no file, on a laptop and on the hub, and records
   `modified` and `missing` as in a mutable folder.
3. An edit becomes a conflict everywhere, also from a push without a fetch; an
   edit of a copy; the original is back in the same sync; an entry with
   `agreed_deleted` replaces; an edit on the hub's disk reaches no laptop that
   has the original, then the original returns and the hub's version lands
   beside it; a new laptop takes the hub's version; damage as in 3.1; a keeper
   asks before it replaces; an edited database in use is not sent in three
   syncs that end `partial`, then once after the close; a new one is sent.
4. A file, a folder, a file that only the hub has, a changed file, a hub that
   can't be reached, a cut before step 3, `--dry-run`.
5. Each kind of pair; two candidates; an edit in place; an offloaded
   original; a database in use; several pairs without `--yes`; `--dry-run`
   moves no file; a hub that can't be reached; a kill after step 4 and after
   step 5, then a plain sync and the command again; a second hub that missed
   the deletion; a second laptop that synced between the steps, and one that
   synced after; two laptops with different versions.
6. Each cell of 15.5; ten names and the rest as a number; a machine that
   never heard the mode; no line for a renamed file, an offloaded file and a
   file under `mutable_names`.

Real programs, a hub and two laptops: a deleted file comes back, an edit ends
as two files, `replace` as one with the original in the hub's history, `delete`
on a laptop as none, and an edit on the hub's disk as two, on all three.
