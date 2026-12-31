---
title: CLI reference
description: Every squirrel command, subcommand, argument, and flag.
---

Every command inherits two persistent flags from the root command:

| Flag | Default | Meaning |
|---|---|---|
| `--config` | OS-resolved default (`~/.squirrel/config.toml`) | TOML config file path (env: `SQUIRREL_CONFIG`). |
| `--db` | from config, else `~/.squirrel/index.db` | SQLite database path; overrides `db` in config. |

Resolution precedence for the database path is `--db` > config `db` field >
`$HOME/.squirrel/index.db`. A config named with `--config` or `SQUIRREL_CONFIG`
has no default: when it sets no `db` and `--db` isn't given, every command that
needs the index stops.

## Command summary

```
squirrel index   <volume>            [--shallow] [--dry-run] [--workers N] [--progress]
squirrel sync    [<volume>]          [--to DEST] [--dry-run] [--init] [--progress]
squirrel status  [<volume>]
squirrel verify  [<destination or machine>]
squirrel verify clear-alarm <destination or machine>
squirrel offload <volume> [path...]  [--older-than DUR] [--dry-run] [--per-file]
squirrel tombstone <volume> [path...]
squirrel delete  <volume> <path>...  [--dry-run]
squirrel query   [<hash-or-path>]    [--history] [--duplicates] [--missing] [--from NODE]
squirrel runs                        [--volume NAME] [--limit N] [--failed] [--changes]
squirrel runs fail <id>
squirrel volumes
squirrel restore <volume> [path...]  [--from NAME] [--to PATH] [--dry-run] [--in-place]
squirrel restore --whole-computer --from NAME [--snapshot NAME] [--execute] [--yes] [--force]
squirrel destination reset <dest>    [--yes] [--dry-run] [--forget-offloaded]
squirrel key new
squirrel key check
squirrel config check
squirrel node pair <peer>            [--local-endpoint URL] [--peer-endpoint URL]
                                     [--peer-fingerprint sha256:HEX]
squirrel db backup                   [--to PATH] [--keep N]
squirrel db check
squirrel db restore <snapshot>       [--force]
squirrel db schema
squirrel tui
squirrel agent
squirrel agent cert                  [--force]
squirrel version
```

Commands split into two families ([UX principle 2](https://github.com/martinbezap/squirrel/blob/main/design/ux-principles.md)):
**introspection** (`status`, `runs`, `query`, `volumes`,
`config check`, `db schema`, `db check`, `tui`) is safe at
any time and mutates nothing, as does `tombstone` without a path; **change** (`sync --init`, `offload`, `restore`
(with `--whole-computer`, only with `--execute`), `destination reset`, `verify clear-alarm`,
`db restore`, `agent cert`, `node pair`, `key new`, `key check`,
`tombstone` with a path, `delete`) is deliberate and typed by hand on purpose. `restore --whole-computer` without `--execute` belongs to the introspection half: it
answers "what can be restored from here" and stops.

[`verify`](#squirrel-verify) straddles the two on purpose, and is listed in
neither: it is read-only *against the remote*, but writes what it learns
locally — what it found, renewed durability evidence, and an alarm latched on a
mismatch. It is a question whose answer squirrel keeps.

---

## squirrel

**Local content-addressed file indexer.**

A bare `squirrel` with no subcommand opens the [TUI](/squirrel/guides/tui/) when
both stdin and stdout are TTYs; otherwise it prints help.

---

## squirrel index

**Walk a config-declared volume, hash regular files, and update the index.**

```
squirrel index <volume>
```

Takes exactly one positional argument — a volume name declared in config.
Indexing by raw path is not supported. See [Indexing](/squirrel/guides/indexing/).
A folder of an indexed volume that has no `.squirrel-volume` marker and holds none
of its files is refused, and nothing is recorded as missing: see
[a missing or empty folder](/squirrel/guides/restore/#a-missing-or-empty-folder).
While a [restore of the folder is unfinished](/squirrel/guides/restore/#a-restore-that-didnt-finish),
it records no file as missing, and says so with the command that finishes the
restore.
While a sync from another machine is being received into the volume, the command
is refused: it exits non-zero, records no run and names the sync's run. See
[indexing beside a sync](/squirrel/guides/indexing/#beside-a-sync-from-another-machine).
A file or folder that
[can't be read](/squirrel/guides/indexing/#what-cant-be-read) is skipped. The command
names each one and exits non-zero. It does the same for a file that vanished while the
run worked, but that run stays `success`, and the next one records what is gone.
On a machine that others sync to, the command warns about files that are
[gone from its disk](/squirrel/guides/peer-sync/#a-file-that-vanishes-from-the-hub),
and names the first.

In an [archive](/squirrel/guides/peer-sync/#archive-and-mutable-folders), on a machine
that syncs the folder to a hub, it also names what the next sync brings back, and which
old names it takes away:

```
Edited: cat.jpg, dog.jpg. The next sync brings the originals back and keeps your versions beside them.
Missing: bird.jpg. The next sync brings them back. To delete them for good, run `squirrel delete pictures <file>`.
Renamed: cat.jpg to kitten.jpg, a.jpg to trips/a.jpg. The next sync takes the old names away everywhere.
```

It names the first 20 files of each kind, and the number of the rest. A renamed file is
one that is gone from its name while another file of the folder has its content. Where
several have it, the line names the one that was listed last. The lists hold the files
that a hub has another version of or still has at their name. So a new file, an offloaded
one, an ignored name, a file that `mutable_names` makes mutable and a database that a
program has open are not in them, and a mutable folder and a hub get no list. A
machine that no hub has told the mode yet names the files without the second sentence.
The agent's index runs don't name files. [`squirrel status`](#squirrel-status) says when
there are edited or missing ones.

| Flag | Default | Meaning |
|---|---|---|
| `--shallow` | `false` | Skip rehash when `(size, mtime)` match the stored row. |
| `--dry-run` | `false` | Report what would change without writing to the database. |
| `--workers` | `0` (= `NumCPU()`) | Number of hashing workers. |
| `--progress`, `-P` | auto on a TTY | Show live progress; `--progress=false` forces off. |

---

## squirrel sync

**Push configured volumes to their destinations.**

```
squirrel sync [<volume>]
```

Optional single positional. No arg = every `(volume, destination)` pair; one arg
= every destination for that volume; `--to` narrows to one pair. See
[Syncing & first use](/squirrel/guides/syncing/).

A sync to a machine first
[brings that machine's new files and edits into the folder](/squirrel/guides/peer-sync/#new-files-and-edits-come-here-first),
and both machines delete [what was deleted on the other](/squirrel/guides/peer-sync/#deleted-files).
After the push it indexes the folder to list them. Its report counts them and names what
needs a look:

```
  fetched=2 replaced=1 bytes=481233 left=1 failed=0
    replaced notes.txt, the old version is kept in .squirrel-history for at least 24h
    left on hub trips/Dog.jpg: "trips/dog.jpg" is already here
  1.2 KiB of old versions kept in .squirrel-history for at least 24h
  behind report.txt: an old version, which hub has replaced since
  conflict plan.txt: edited here and on another machine, both versions are kept
    this machine's version is now plan (edited on laptop, 29 December).txt, and the next sync brings the other one
  conflict cat.jpg: the version on hub keeps the name, and this one is kept beside it
    this machine's version is now cat (edited on laptop, 29 December).jpg
```

| Line | Meaning |
|---|---|
| `fetched=` | New files brought here, files replaced with a later version, the bytes of both, files left on the machine on purpose, and files that could not be fetched. Missing when there was nothing to fetch. |
| `left on <machine> <path>` | Why this file stays there. It changes no status. |
| `not fetched <path>` | What went wrong. The run ends `partial`, and the next sync tries again. |
| `not listed yet` | The index run after the fetch failed, and why. Run `squirrel index` before you delete or rename a fetched file, or it comes back. |
| `fetch stopped` | Something else works on the folder here. The push went on, and the next sync fetches the rest. |
| `behind <path>` | This machine has [an old copy](/squirrel/guides/peer-sync/#an-old-copy-never-replaces-a-newer-version), which the other has replaced since. Nothing was sent, and the run ends `partial`. The next sync brings the later version, unless a folder has taken the place of the file there. |
| `<path> was changed on <machine> itself` | The original of an archived file is [back at its name there](/squirrel/guides/peer-sync/#an-edit-in-an-archive), and the line names the file with the changed version. It changes no status. |
| `warning: <path> was changed on <machine> itself, and the version that was offloaded or removed here is no longer at that name there` | An archived file which is offloaded or missing here was changed on that machine's own disk. A machine which still has the version from here [sends it back](/squirrel/guides/peer-sync/#an-edit-in-an-archive) with its next sync. One line covers several files, with their number. It changes no status. |
| `conflict <path>` | [Edited on two machines](/squirrel/guides/peer-sync/#the-same-file-edited-on-two-machines), or [edited in an archive](/squirrel/guides/peer-sync/#an-edit-in-an-archive), where the sync brings the other version back before it ends. The line below names the file with this machine's version, or says why it could not be renamed yet. The run ends `partial`. |
| `replaced <path>, the old version is kept in .squirrel-history` | Where [the old version](/squirrel/guides/peer-sync/#where-the-replaced-version-goes) of a replaced file is, and for how long at least. Missing where `keep_replaced_for` is `"0s"`. |
| `<size> of old versions kept in .squirrel-history` | The bytes of the versions that this sync moved there, which still take space on the disk. |
| `a program wrote into an old version` | A file that a program wrote into after a sync had replaced or removed it is back in the folder, under the path that the line names. |
| `warning: <n> old file(s) in .squirrel-history have waited long enough and stay` | Their time is over and this sync could not remove them. The line names the first and says why, for example that the other machine gave no answer. It changes no status. |
| `deleted here, as on another machine: <n>` | Files removed from the folder here because another machine deleted them, their paths, and how long the old files are kept. |
| `deleted on <machine>: <n>` | Files you deleted here that are now in that machine's history, and their paths. |
| `not deleted on <machine>: <path>` | The file there is another version, or that machine could not keep it. It stays there, and the next sync brings it here. |
| `<path> was deleted on another machine` | This machine had sent a file that was deleted elsewhere. The run ends `partial`, and the next sync removes it here. |
| `<path> was deleted on another machine and stays here` | Why this sync did not remove it, for example that the other machine's copy is [damaged](/squirrel/guides/peer-sync/#a-damaged-copy-on-the-hub), or that you edited the file since the last index run. The run ends `partial`, and the next sync tries again. For a damaged copy, `squirrel index <volume>` on the other machine ends it. |
| `<n> file(s) are gone from this machine and wait` | [Many deletions](/squirrel/guides/peer-sync/#many-deletions-wait-for-you) wait until you confirm them or put the files back. It changes no status of the run, and `squirrel status` is amber. |
| `would fetch <path>`, `would replace <path>`, `would remove <path>`, `would delete <path>` | With `--dry-run`: what the sync would bring, remove here and delete on the other machine. |

It names up to 100 files of each kind.

| Flag | Default | Meaning |
|---|---|---|
| `--to` | all | Limit to this destination name. |
| `--dry-run` | `false` | Preview what a push would transfer, and what a sync to a machine would fetch, without transferring. No runs row is written, except by a sync to a machine. |
| `--confirm-deletions` | `false` | Delete the files that wait for you on the other machines. Needs the volume. |
| `--init` | `false` | Authorise first-use destination bootstrap. |
| `--progress`, `-P` | auto on a TTY | Show live transfer progress (files, bytes, rate, ETA). |

---

## squirrel status

**Show per-target sync coverage and durability, and the offload-ready total.**

```
squirrel status [<volume>]
```

Optional single positional; omitted = every declared volume. No flags. The
read-only "am I safe?" answer: per volume, when it was last indexed, then one
row per configured target with its role, last sync, state, durability coverage,
verify method, and evidence age — then the fleet block below, and the volume's
offload readiness. A sync from before a
[`destination reset`](#squirrel-destination-reset) of its target no longer
counts, so the row of a target in `sync_to` isn't green until the next sync
lands: it reads `never-synced`, unless an alarm or the last sync has a word of
its own, such as `refused` or `failed`. A volume whose folder doesn't exist
reads amber, with
`index: folder missing`, and so does an indexed one whose folder has no
`.squirrel-volume` marker, with `index: folder has no marker`. A folder whose
marker names another volume is amber too. So is one whose `path` in the config
differs from the path in the index, since `index`, `sync` and `offload` refuse
it. The index line names both paths:

```
  index: folder is at "/home/you/Documents" in the index but config says "/mnt/disk/Documents": index, sync and offload refuse it until `path` is "/home/you/Documents" again
```

```
docs  /home/you/Documents  [amber]
  index: 8s ago
  TARGET  ROLE  LAST SYNC  STATE         DURABLE  METHOD  EVIDENCE
  nas     sync  never      never-synced  —        —       —
  offload: no policy
overall: amber
```

The index line also says whether the last index run got through the whole folder. It goes by
the last run that ended as `success`, `partial` or `failed`. A run that still works or
was [`aborted`](/squirrel/concepts/runs/), such as at a restart of the agent, changes
nothing.

| `index:` | Level | Meaning |
|---|---|---|
| `never indexed` | amber | No index run of the folder has ended yet. |
| `2h ago` | by the rest | The last index run skipped nothing. The agent's frequent run [doesn't open a file it knows](/squirrel/guides/indexing/#what-cant-be-read). |
| `2h ago, incomplete: …` | amber | The last index run couldn't read some files or folders. The line names the first three and how many there are. Deletions in this folder wait until they can be read, as no vanished file is recorded as missing meanwhile. |
| `2h ago, failing: …` | amber | The last index run failed, with this error. The age is that of the last run that got through, or `never indexed`. |

```
  index: 2h ago, incomplete: couldn't read 2 paths: "2026", "new-photo.jpg"; deletions in this folder wait until they can be read
```

A sync still copies what the index holds, so its row can read `ok` beside an amber
folder. Let the user of `squirrel` read the paths, or take them out of the folder, then
run `squirrel index <volume>` or wait for the agent's next one. The root of a disk also
holds folders of the system that nobody may read, such as `.Trashes`: use a folder below
it as the volume. A machine that only
receives syncs indexes on its own only with `index_every` or `full_index_every`:
without one, its folders read `never indexed` until you run `squirrel index` once.

A volume with [deletions that wait](/squirrel/guides/peer-sync/#many-deletions-wait-for-you)
is amber, and a line says how many and what to do.

On a machine that syncs an [archive](/squirrel/guides/peer-sync/#archive-and-mutable-folders)
to a hub, a line says that files were edited or are missing here since a hub last had them:

```
  3 edited and 1 missing file(s) in this archive, such as cat.jpg: the next sync brings the originals back and keeps your edited versions beside them. `squirrel index pictures` names them.
```

It counts the files that [`squirrel index`](#squirrel-index) names as edited and missing, as
of the last index run, also one of the agent. Renamed files aren't counted. A machine that no
hub has told the mode gets no line. It changes no colour: the next sync settles these files.

On a machine that no other syncs to, a line counts the
[old files that wait](/squirrel/guides/peer-sync/#where-the-replaced-version-goes) in the
folder's `.squirrel-history/`, with their size, and those that waited longer than
`keep_replaced_for`. It changes no colour.

A sync that was interrupted, as by Ctrl-C, a power cut or `kill`, holds the
row of its target at amber until a later sync of the folder to that target has
succeeded or ended with a word of its own. The row reads `interrupted`, unless
it has an alarm, a refusal or a failed sync to show. A line under the grid gives
the way on:

```
  nas: a sync was interrupted before it finished: run `squirrel sync docs --to nas`
```

A sync stopped with Ctrl-C, or by stopping the agent, ends as `aborted`, and
[so does a killed one](/squirrel/concepts/runs/#runs-of-a-killed-process).

A sync that still works changes nothing. `status` tells it from a killed one by
the [lock its run holds](/squirrel/concepts/runs/#runs-of-a-killed-process).

`DURABLE` says, for a target in `offload_requires`, whether
[`offload`](#squirrel-offload) would free every file of the folder as far as
that target goes:

| `DURABLE` | On a target in `offload_requires` |
|---|---|
| `yes` | `offload` refuses no file there, as far as this machine's records go, and a destination this machine pushes to has every version in the folder's [history](/squirrel/reference/on-disk-layout/#the-history-goes-to-the-backups). |
| `no` | `offload` refuses at least one file there, or the destination lacks a version in the folder's history, and the row is amber, or red where something worse stands. A target that `sync_to` doesn't name and this machine never synced the folder to reads `no` even while the folder is empty. |
| `n/a` | The folder holds no file on this machine. |
| `unknown` | The [TUI](/squirrel/guides/tui/) has no current count of the files. |

Every file counts, also one that another machine sent here, except the
[files beside a database](/squirrel/guides/peer-sync/#a-database-that-a-program-has-open). A file can be
refused because it has not been synced yet, a `verify` pass, a
[refused sync](/squirrel/guides/verification/#a-sync-refused-a-destination) or
[a whole-computer restore or `db restore`](/squirrel/guides/disasters/#renew-the-proof-before-you-offload)
withdrew its proof, `key.txt` or the last [kit check](#squirrel-key-check) lacks
a key it needs, the evidence is older than `offload_max_evidence_age`, or the
server never proved it. A name that the config declares neither as a destination
nor as a node refuses every file: `offload` stops with an error.
`squirrel offload <volume> . --dry-run` names the reason and deletes nothing. A
`yes` on one target frees nothing by itself: a file goes only when every required
target passes it. `METHOD` and `EVIDENCE` describe only the files that first
appeared on this machine.

On a target that `offload_requires` doesn't name, `DURABLE` reads `no` when a
file in the folder is missing there, as the fleet block below
counts it, or the recorded coverage doesn't reach every file that first appeared on this
machine. That `no` leaves the light as it is.

The column speaks from this machine's own records: `status` contacts no
destination and no peer.

A destination or machine whose last [`verify`](#squirrel-verify) did not succeed
holds the volume at amber, or red where something worse stands. Its row reads
`verify-failed`, unless an alarm or the last sync has a word of its own. A line
under the grid gives the reason and what to do:

```
  nas: verify failed 3h ago: read object checksums from "nas": list objects: permission denied; run `squirrel verify nas`
```

A destination that holds something of the volume, though the config no longer
names it for that volume, has no row but still gets the line. Where something
was found missing or changed, the line also names the section of the
[verification guide](/squirrel/guides/verification/) with the repair.

A check of a destination that could not finish ends the line with both ways on,
because a disk that is broken for good looks like one that is only unplugged:

```
  usb: verify failed 3h ago: destination "usb" has no root at /Volumes/usb/squirrel — the disk may not be mounted, or the root is wrong: stat /Volumes/usb/squirrel: no such file or directory; make sure that it is connected and readable, and run `squirrel verify usb`. If it is broken for good, `squirrel destination reset usb --dry-run` lists what would be given up.
```

It lasts until a later pass succeeds, or a
[`destination reset`](#squirrel-destination-reset) drops the records. After a
loss or anything `unchecked`, that pass must count nothing `unchecked`.
[`verify clear-alarm`](#squirrel-verify-clear-alarm) ends the alarm and leaves this,
while a [tombstone](#squirrel-tombstone) that ends the alarm ends this too.
No failed `verify` stands where nothing is left to check: every copy recorded on
the destination is a loss that somebody accepted, and none of the lost content is
in a file here. Once a [`sync`](#squirrel-sync) writes a copy there again, it
stands until a pass succeeds.

After [a whole-computer restore](#restoring-a-whole-computer) or [`db restore`](#squirrel-db-restore),
each destination the installed index had a push to and records a copy on reads
`unverified`, and amber, until a `verify` of it has finished:

```
  usb: not checked since the index was restored from a snapshot 2h ago: run `squirrel verify usb`
```

A destination that holds [offloaded files](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked),
removed here to free up space, of the volume reads `unverified`, and amber, once
it has had no successful check for `verify_warn_after` (30 days by default),
counted from the volume's first sync there where that is later:

```
  usb: holds offloaded files, last successful check 34d ago: run `squirrel verify usb`
  archive: holds offloaded files and has had no successful check yet: run `squirrel verify archive`
```

The same holds for a machine under `[nodes]` on whose word files were
offloaded, counted from the first `offload` that offloaded one it is not
recorded to have lost. An
[offloaded file it lost](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file)
turns the volume red, and the line under the grid names the file.

A destination or machine with a standing
[alarm](/squirrel/guides/verification/#a-mismatch-latches-an-alarm) that no
volume names in `sync_to` or `offload_requires` has no row, so a line above the
grid names it, since when, what was found and `squirrel verify <name>`,
and holds the report at red on every scope.

So does the line about
[files that vanished from the hub](/squirrel/guides/peer-sync/#a-file-that-vanishes-from-the-hub),
under this machine's name. It stays when the files are back, until
[`verify clear-alarm`](#squirrel-verify-clear-alarm):

```
nas: files lost, first noticed 2h ago: gone from this disk without `squirrel delete`: "pictures/cat.jpg" and 2 more; a file of the folder comes back with the next sync of a machine that has it, an old version in .squirrel-history does not. Once you have seen this: `squirrel verify clear-alarm nas`
```

The [agent](/squirrel/guides/agent/) applies a config edit itself, but part of
one can need a restart — its listener, its credentials, its database. When it
does, a line above the grid names exactly which keys, and holds the report at
amber until the restart happens:

```
config on disk has changed; the agent applied what it could and agent.auth.token still need a restart (/home/you/.squirrel/config.toml, noticed 12m ago)
```

The same line reports an edit the agent could not adopt at all — a file that no
longer parses — in which case it is still running the last config it loaded, and
names the keys that wait for a restart beside it. `status` cannot report on the
volumes of such a file: it fails with the reason, and prints that line first where
it finds the index without the file, at the default path or with `--db`. Where it
finds none, it asks for `--db`.

A config with an [encrypted destination or a key file](#squirrel-key) can add
lines above the grid too. These hold the report at amber, on every scope: the
key file lacks a key that a kit check recorded, it can't be read or parsed,
other users can read it, or stored files need a key that neither it nor the last
kit check holds. That last line names the destination, the number of files or
packs, the key and the two ways on.

```
the key file /home/you/.squirrel/key.txt lacks key 3f9a0c2b51d7e846, which a kit check recorded: copy what is missing in from a kit that holds it, each line to its place. If no copy holds it, save the key file as a new kit and run `squirrel key check`, which records it as lost
```

With an encrypted destination, a reminder asks for a
[kit check](#squirrel-key-check) once the last match is more than 30 days old,
when there is none, or when the key file holds a key no check has seen. The
reminder changes neither the traffic light nor the exit code. A file sealed with
a key that no check has seen is another matter: `offload` refuses it, so a
required destination reads `DURABLE no` and amber until you run the check.

```
kit check due (last: 34 days ago): run `squirrel key check`
```

Below the target grid, a **fleet** block answers where else the volume lives —
the other machines as well as the destinations — and how current each copy is
relative to this one:

```
  FLEET      KIND         STATE     MISSING  LAST CHANGE  LAST VERIFIED  AS OF
  nas        node         same      0        4m ago       unknown        4m ago
  htpc       node         behind    12       6d ago       unknown        5m ago
  usb        destination  same      0        1h ago       2d ago         1h ago
  archive    destination  same      0        1h ago       never          1h ago
  s3archive  relayed      ahead     0        unknown      unknown        1h ago
  laptop     node         unknown   —        20m ago      unknown        20m ago
```

`KIND` says what sort of place it is, in this config's terms: a peer **node**, a
**destination** this machine drives itself, or **relayed** — a name this machine
has no config for, known from a peer's
[durability pull](/squirrel/guides/peer-sync/). A destination only the hub
pushes to is relayed from every edge machine's seat, and so is a destination
dropped from the config that still holds copies of this content.

A target in `offload_requires` that this machine neither syncs to nor has ever
pushed the volume to can never free a file here, whatever a peer reports about
it. Its row is amber, `DURABLE` reads `no`, and one line under the grid says why:

```
this machine has never pushed the volume to s3archive itself: sync it there from this machine, or take s3archive out of offload_requires
```

`STATE` compares that place's content with this machine's: **same**, **behind**
(it lacks files — `MISSING` counts how many), **ahead** (it holds content this
machine has never seen), **diverged** (both), or **unknown**. `MISSING` counts:

- A file in the folder that the place's recorded coverage doesn't reach. For a
  place this machine pushes to, also a file that the last successful sync of the
  whole folder can't have carried: one that appeared after that sync, or came
  back after it, or arrived in a run that had not ended when it started. A file
  that the place sent here itself is not missing there. The files beside a database count
  on a destination alone: a sync to a machine leaves them out.
- A file in the folder whose every copy at a mirror or encrypted destination is
  lost. The next sync of a mirror writes it again. An encrypted destination with a
  lost pack refuses every sync, so the file stays counted there until `verify`
  finds the copy back, or a [`destination reset`](#squirrel-destination-reset)
  lets a sync upload it again.
- A version that only the folder's
  [history](/squirrel/reference/on-disk-layout/#the-history-goes-to-the-backups) has and
  that a destination in `sync_to` has no copy of, or only a lost one. The next sync sends
  it.
- An offloaded file that a destination in the config has no record of, or only a lost
  one. A machine keeps no record per file. It holds a
  offloaded file when their recorded coverage reaches it and a successful sync of the
  whole folder there, from this machine, ran while the file was here: it started
  after the run that brought the file had ended, and before the run that offloaded
  it. A sync from before a [`destination reset`](#squirrel-destination-reset)
  doesn't count. For a file that was offloaded, copied back and offloaded again, a sync
  while it was away counts too, because the index keeps only its first
  appearance and its last offload. A file that a machine sent here is not missing
  there. A
  destination added after files were offloaded never gets them, so it reads `behind`
  with their number. `behind` alone turns no light.

A `MISSING` of `—` is not zero: it means nothing here records what that place
holds, which is the normal reading for a machine that pushes *to* this one, and
for a destination that has recorded no durability for this volume yet, or whose
record [`restore --whole-computer`](#restoring-a-whole-computer) or [`db restore`](#squirrel-db-restore)
stopped counting.

An offloaded file that no configured destination or machine is proven to hold gets a
line under the block, and holds the volume at amber:

```
  3 offloaded files have no proven copy (first 2019/a.jpg): `squirrel tombstone photos` lists them and says what to do. It changes nothing.
```

A destination holds a file when a verified record there counts for
[`offload`](#squirrel-offload). A machine holds it when a sync of the whole
folder there, from this machine, ran while the file was here, as above. That is
this machine's record of the sync, so a file deleted on the other machine since
then still counts. A file that the machine sent here takes such a sync too,
because the machine may have offloaded it since. A machine that a check found
without the file no longer counts. A file on this machine with the same content
counts too.

A file with a [tombstone](#squirrel-tombstone) that counts gets a line of its
own instead, which turns no light:

```
  2 offloaded files are gone forever, which you accepted: `squirrel tombstone photos` lists them
```

`LAST CHANGE` is when content there last moved as far as this machine knows.
`LAST VERIFIED` is when the copies there were last checked. For a destination
that `verify` runs on it is the age of the last successful check, and `never`
without one. A push doesn't renew it. For a machine and for a relayed
destination it reads `unknown`: this machine has only the time of a push there.
`AS OF` is when this machine last heard from that place at all — every other cell
in the row is a fact as of that moment and no later. A place that has gone dark
past its cadence keeps its last known figures and its `STATE` reverts to
**unknown**, so it reads as out of contact rather than healthy. A row's severity
is the age of what this machine knows, judged against the same cadence the grid
uses — so the block sharpens the answer without ever reddening a report the grid
calls green, and a backlog waiting for the next scheduled sync is not a fault.

Every figure is computed from this machine's own index — the durability
watermarks that already flow between peers — so the block costs no network round
trip and works the same on a laptop as on the hub. The one thing it cannot count
is the *ahead* direction: a watermark says content exists somewhere this machine
has not seen, but not how many files, so `MISSING` never fills in for it.

The **exit code** carries the worst level, so the same command scripts a health
check without parsing the grid:

| Exit | Level | Meaning |
|---|---|---|
| `0` | green / neutral | Caught up within cadence and durable where policy requires; nothing to report. |
| `1` | amber | Not caught up yet, needs a one-time bootstrap, a sync was interrupted, `offload` would refuse a file on a required target, the agent's config has drifted from the file on disk, the key file needs attention, a destination's or machine's last `verify` did not succeed, a destination has not been verified since a whole-computer restore or `db restore`, a destination or machine that holds offloaded files has had no successful check for `verify_warn_after`, an offloaded file has no proven copy and no accepted loss, a folder's restore is unfinished, or a volume's index is never indexed, incomplete or failing, its folder is missing or not the one indexed, or its `path` differs from the index. Recoverable and expected. |
| `2` | red | A latched alarm, a failed or regressed sync, or a pair far past its cadence. |

Passing a volume name scopes both the grid and the exit code to that volume, so
a per-volume check is not reddened by an unrelated one. The lines above the grid
are the exception: they are node-wide, so they are reported, and what they add
to the exit code counted, on every scope. The TUI dashboard renders the same
facts from the same query layer — see [Terminal UI](/squirrel/guides/tui/).

---

## squirrel verify

**Re-check what squirrel recorded storing on a destination: objects and packs against their upload fingerprints, a mirror's copies by size, mtime and content. For a machine, ask whether it still holds the files offloaded on its word.**

```
squirrel verify [<destination or machine>]
```

Optional single positional. If omitted, verifies every `local` and `sftp`
destination and every machine under `[nodes]` in config (sorted). A machine
[is asked about the files offloaded on its word](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file):
one that lacks any raises its alarm and fails the pass, and where no file was
offloaded on its word the command says that there is nothing to check.
No flags. See
[Offsite verification](/squirrel/guides/verification/).

Only
[one check of a destination](/squirrel/guides/verification/#one-check-of-a-destination-at-a-time)
runs at a time.

On a [mirror](/squirrel/guides/verification/#mirrors), every copy is checked by
size and mtime. An sftp server with `sha256sum` and `xargs` then
[hashes every copy that has a fingerprint](/squirrel/guides/verification/#a-mirror-on-sftp).
Of the others, the pass reads the unverified ones and a rotating tenth of the
rest, downloading them over sftp. A pass over an sftp mirror writes a few random
bytes under `.squirrel-staging/` and removes them, to learn what the server's
commands see.

An object or pack gets its fingerprint when it lands, where squirrel compares it
with the bytes it sent. A pass records none afterwards: an artifact without one
stays pending and never counts for [`offload`](#squirrel-offload). A file the
pass fails to read doesn't stop it: it checks the others, then exits non-zero.
That file stops counting for [`offload`](#squirrel-offload), without an alarm,
until a pass reads it again.

On an [encrypted](/squirrel/layouts/encrypted/) destination the pass also checks
that the key file holds the keys each recorded file needs, before it opens the
root. A file that needs another is a finding: the pass names the key, counts the
file as `lacking_key`, raises the alarm and exits non-zero.

A clean pass with nothing `unchecked` renews the destination's durability
evidence, and stamps it content-verified for each volume that synced there since
the last reset and has no file waiting for a fingerprint, present or once
uploaded. A mismatch **latches a standing alarm**
on the destination that survives the run and shows on every surface until it is
cleared. A copy, object or pack found gone or changed stops counting for [`offload`](#squirrel-offload), and
its volumes' evidence drops to `presence+size`. A mirror's next push writes the
lost copy again; a lost object or pack
[takes a repair](/squirrel/guides/verification/#repairing-a-lost-object-or-pack).
A lost mirror copy that is
[back where it was](/squirrel/guides/verification/#a-lost-mirror-copy-that-is-back)
counts again after a pass that read it and found its content. A pass lists as
missing each lost mirror copy that no finished pass has reported, as an earlier
version where a later one took its path. A mirror that
holds no copy at all still has a run while the pass looks for the lost ones. That
run counts as no check, unless a lost copy is back or one is still to report.
A [`sync`](#squirrel-sync) latches the same alarm when it
[finds a copy lost that it can't write again](/squirrel/guides/verification/#a-mismatch-latches-an-alarm).
A lost object or pack whose alarm
[`verify clear-alarm`](#squirrel-verify-clear-alarm) or a
[tombstone](#squirrel-tombstone) ended is named on each pass
and counted as `still_lost`, without failing it. While that is every object and
pack recorded there, or every file a machine is asked about, the pass counts as
no check. On a destination it ends no failed one either:
[`status`](#squirrel-status) drops that one only where nothing is left to check
there.

### squirrel verify clear-alarm

**End the standing alarm of a destination or machine.**

```
squirrel verify clear-alarm <destination or machine>
```

Exactly one positional — the destination's or machine's name. No flags. Ends the
red alarm raised by a verify mismatch, or by a sync that found lost content, for
copies that you don't need there because the file is safe elsewhere. The raise
and the clear both survive in the audit trail with the operator recorded. It
accepts no loss of a file: a file without any copy stays amber in
[`status`](#squirrel-status) until it has a [tombstone](#squirrel-tombstone).
Where the alarm is about nothing but such files, their tombstones end it, and you
don't need this command.

With the name of this machine it ends the line about
[files that vanished from the hub](/squirrel/guides/peer-sync/#a-file-that-vanishes-from-the-hub).
Nothing else ends that one.

```
$ squirrel verify clear-alarm usb
usb: photos/2019/a.jpg is lost there
usb is no longer in alarm. A new loss there raises the alarm again.
Its line in `squirrel status` stays amber until the next check: run `squirrel verify usb`.
```

The last line appears while a failed check of that place still stands, which it
doesn't where [nothing is left to check](#squirrel-status) there.

On an encrypted destination it also
[records that each lost object and pack raises no alarm again](/squirrel/guides/verification/#clearing-the-alarm-of-a-lost-object-or-pack).
On every destination it exits non-zero, changing nothing, where the destination
lost more than a finished `verify` reported. It prints one line for each lost
object and pack it covers, for each lost mirror copy that no earlier
`verify clear-alarm` covered, and for each offloaded file a machine lost.

What was found stays in force: clearing an alarm proves nothing about the bytes. A
subsequent clean verify pass also clears the alarm on its own, unless it counted
files as `unchecked`, the destination was reset after the alarm was raised, an
object or pack recorded there has lost its verified mark or been found gone and
not covered by a `verify clear-alarm`, or a mirror still lacks a copy it lost, which a sync
has to write again or a pass has to find back. See
[A mismatch latches an alarm](/squirrel/guides/verification/#a-mismatch-latches-an-alarm).

---

## squirrel offload

**Delete local bytes whose content is durable on every required target.**

```
squirrel offload <volume> [path...]
```

First positional is the volume; remaining positionals are volume-relative file or
directory-prefix paths. At least one selector (a path or `--older-than`) is
required; a volume without an `offload_requires` policy is refused. Gate refusals
are reported in aggregate — grouped by target and cause, with each required
target's satisfied count — see
[Reading a refusal](/squirrel/guides/offloading/#reading-a-refusal).

It leaves a file that changed less than
[`offload_min_age`](/squirrel/guides/offloading/#a-file-that-changed-lately-stays)
ago, by default seven days, also one that you name, and the report counts these
files. `--older-than` takes the place of that setting, shorter or longer.

It picks none of the [files beside a database](/squirrel/guides/peer-sync/#a-database-that-a-program-has-open),
and it leaves a database that is in use.

Right before it frees files, offload
[looks at each required destination](/squirrel/guides/offloading/#a-required-destination-is-looked-at)
for what it is about to rely on, and
[asks each required node](/squirrel/guides/offloading/#a-required-node-is-asked)
which of the files it still has, and the node reads each of them in full before it
says so. It frees nothing on the proof of a destination
it can't look at or one that lies inside the folder, of a node it can't reach or
that looks at this very folder, or of a node that has an offload of the volume
open itself. So a destination has to be mounted or reachable for offload.
Its run stays open while its process works: neither a starting
[agent](/squirrel/guides/agent/#runs-of-a-killed-process) nor
[`squirrel runs fail`](#squirrel-runs-fail) ends it.

Offloads of different folders work at once. While any of them does,
[`destination reset`](#squirrel-destination-reset),
[`db restore`](#squirrel-db-restore) and
[`restore --whole-computer --execute`](#restoring-a-whole-computer) refuse, and offload refuses while one of
them works, so that no file it deletes drops out of the index. The one that
refuses changes nothing: wait until the other has ended, or end its process,
then run the command again. The lock ends with the process, however it ends. A
`--dry-run` works beside a reset.

A file on an encrypted destination counts only while the keys it needs are in the
key file and in the last [kit check](#squirrel-key-check); a refusal names the
key that is missing. See
[The durability gate](/squirrel/guides/offloading/#the-durability-gate).

| Flag | Default | Meaning |
|---|---|---|
| `--older-than` | — | Only files whose indexed mtime is older than this duration (Go durations like `720h`, or whole days like `90d`). Takes the place of `offload_min_age`. |
| `--dry-run` | `false` | Report what would be offloaded now, looking at each required destination and asking each required node, without deleting anything. A node reads no file for it. |
| `--per-file` | `false` | Also list every blocked file with its own gate reasons; refusals are aggregated by target and cause otherwise. |
| `--dangerously-trust-last-sync` | `false` | Look at no destination and ask no node: go by the records alone. A loss there since the last sync then deletes the last copy. The output names every target nobody looked at and the age of its last sync, before the first file goes. |

---

## squirrel tombstone

**List offloaded files without a proven copy, and accept that they are gone
forever.**

```
squirrel tombstone <volume> [path...]
```

The first positional is the volume. The others are volume-relative file or folder
paths, matched as [`offload`](#squirrel-offload) matches them.

Without a path the command changes nothing. It lists the offloaded files that
nothing is proven to hold, then the files that are gone forever:

```
$ squirrel tombstone photos
3 offloaded files of photos have no proven copy:
  2019/a.jpg  3.0 MiB  lost at usb
  2019/b.jpg  2.3 MiB  last known at old-disk (not in the config)
  2019/c.jpg  1.0 MiB  no destination has a record of it
Before you give one up, look on unplugged disks, on your other machines and on disks that left the config. After a restore of the index, run `squirrel sync` and `squirrel verify` first: a file counts as safe again once a disk is checked, or once a sync to the machine that holds it ran. A disk that only left the config counts again once it is back there and `squirrel verify` ran. If you find a file, put it back into the folder and run `squirrel index photos`.
To accept that a file is gone forever, name it or its folder, such as `squirrel tombstone photos 2019/a.jpg`. This deletes nothing.

1 offloaded file of photos is gone forever, which you accepted:
  2018/x.jpg  900.0 KiB  tombstone of 2026-12-27
```

The list reads the upload records of the destinations and the losses that checks
found on other machines. `lost at` names a place whose copy was found gone or
changed, `last known at` one whose record no check found lost. An older
version's mirror and another machine keep no record per file, so a copy can be
where the list names nothing.

With paths, each named file without a proven copy gets a tombstone, and so does
every such file below a named folder; `.` names all of them. Naming the file is
the acceptance, and squirrel doesn't judge whether a copy may still be
somewhere:

```
$ squirrel tombstone photos 2019/a.jpg
1 offloaded file of photos has a tombstone now:
  2019/a.jpg  3.0 MiB
usb is no longer in alarm: every file it lost has a tombstone.
```

A file with a proven copy gets none, which includes a file on a disk that is only
unplugged, because its last good check still counts. A path without a file to
tombstone is an error, and then nothing changes, also for the other paths.

A tombstone is one row in the index with the file, the offload that removed it,
the run that placed it, the time and who placed it, recorded as a `tombstone`
audit run. Nothing is deleted: a tombstone that has ended keeps its row, with the
run that ended it. `offload` does not read tombstones. A tombstone changes what [`status`](#squirrel-status), the dashboard
and [`destination reset`](#squirrel-destination-reset) say.

It also ends the [alarm](/squirrel/guides/verification/#a-mismatch-latches-an-alarm)
of a destination or machine that lost a named file, where the alarm is about
nothing else:

- each loss there is accepted. A lost copy, object or file counts once a file
  with that content has a tombstone and none with it, in any folder of any
  volume, is on disk or offloaded without one. An older version, which no file
  holds any more, counts once the file now at each path that held it has a
  tombstone from after the check that found the version lost. So one that is lost
  later keeps the alarm, and so does one of a deleted file, or of a file still in
  its folder. A lost pack counts once each file in it does;
- a finished `verify` has reported each of these losses;
- the last `verify` of the place ran to its end, checked every file and lacked no
  key;
- no [`destination reset`](#squirrel-destination-reset) came after the alarm;
- on a destination, a check has confirmed at least one of the copies still there,
  unless none is left, and none has lost its proof for another reason.

The alarm then ends as [`verify clear-alarm`](#squirrel-verify-clear-alarm) ends
it, over the same losses and with an `alarm-clear` audit entry in your name, and
`status` drops the failed `verify`, also where nothing is left at the place. A
tombstone is no check: a place without a successful `verify` for longer than
`verify_warn_after` still reads amber for the offloaded files it holds until one.
Otherwise the alarm stands, and the command names `verify clear-alarm`.
Where the place records a loss that no `verify` has named yet, it names that
`verify` first.

A tombstone counts while the file is still offloaded by the same offload, until
one of these ends it:

- A [`verify`](#squirrel-verify) of a destination finds the right disk there, and
  the destination has a verified record of the content, when the check begins or
  when it is through. The record can come from a check that was interrupted.
  Findings about other files don't matter, and neither do files that it can't
  read.
- A [`sync`](#squirrel-sync) to a destination succeeds, and the destination has
  such a record.
- A `verify` of a machine hears that the machine holds the file. A `sync` to a
  machine ends none.
- [`restore --whole-computer`](#restoring-a-whole-computer) or [`db restore`](#squirrel-db-restore) installs
  an index copy, which can't know what was proven after it was made.

A file whose tombstone has ended needs a new one once no copy is left again, and
`status` is amber until then. A loss that a later check finds ends no tombstone.

---

## squirrel delete

**Delete files from the hub, and with their next sync from every machine.**

```
squirrel delete <volume> <path>...
```

Each path is relative to the volume and names a file, or a folder with everything
below it; `"."` names all. On the hub, a machine that others sync the volume to,
each file goes to `.squirrel-history/run-<id>/` in the folder, which keeps it
for good, and its path is marked as deleted, as for a
[deletion that a laptop sends](/squirrel/guides/peer-sync/#deleted-files). Every
other machine removes its copy with its next sync, and keeps one that it has
changed since. A folder that this leaves empty goes too.

On a machine that syncs the volume to a hub, such as a laptop, the command picks
the named files from this machine's index and asks the hub to delete those. The
hub moves each that still has this content to its history, and one
[`squirrel sync`](#squirrel-sync), with its report, then removes them here. A file
that is gone from this disk is deleted too. A file stays, with the reason, when
the hub has other content there or none, as for a new file that no sync has sent
yet, or when it is offloaded here or has changed here since the last index run.
Without the hub nothing changes. Where the volume syncs to two machines and one
can't be reached, the output says which one deleted, and the next sync with the
other passes the deletion on.

A volume that no machine syncs, either way, needs no command: delete the files as
usual.

On the hub, a file that is not the one the index lists stays, and the command exits
non-zero and says why, as it does for a path that names no listed file. A file
that no index run has seen yet is not listed, so run `squirrel index <volume>`
first. Files with an [ignored name](/squirrel/reference/configuration/#ignored-names) stay.

```
$ squirrel delete pictures cat.jpg
deleted  cat.jpg
1 file(s) of pictures deleted here. Every other machine removes its copy with its next sync, and keeps one that it has changed since.
They are kept in the history of the folder, /srv/pictures/.squirrel-history. To get one back, copy it to its old place and index the folder, as in:
  mkdir -p /srv/pictures && cp -pn /srv/pictures/.squirrel-history/run-12/cat.jpg /srv/pictures/cat.jpg && squirrel index pictures
```

The next sync of each machine then brings the file again.

On a laptop:

```
$ squirrel delete pictures cat.jpg
deleted on nas  cat.jpg
nas keeps them in the history of the folder, .squirrel-history.
pictures → nas  status=success transferred=0 already_correct=2 errors=0 bytes=0 run=40
  deleted here, as on another machine: 1
    cat.jpg
```

| Flag | Default | Meaning |
|---|---|---|
| `--dry-run` | `false` | List what would be deleted and change nothing. |

---

## squirrel replace

**Make an edited version of a file the one under the file's name, on every machine.**

```
squirrel replace <volume> <path>...
```

An [edit in an archive](/squirrel/guides/peer-sync/#an-edit-in-an-archive) is kept beside
the original, as `cat (edited on laptop, 29 December).jpg`. This command gives such a
version the name `cat.jpg`. Run it on a machine that syncs the volume to a hub. A path
names the edited version, the original where exactly one edited version lies beside it, or
a folder with every such pair below it. An original with several edited versions is left
until you name one.

One file is replaced right away. More than one is only listed, until `--yes`. The list
goes by the names alone, and each file is checked right before it is replaced.

For each file the original moves to `.squirrel-history/run-<id>/` on this machine, and the
edited version takes its name. The command then indexes the volume and syncs it: the file
is uploaded once more under its name, the hub keeps the original in its history, and every
other machine gets the new version with its next sync. Without a connection the command
does its part here and ends with an error that says what carries it on. The original waits
here [like any replaced version](/squirrel/guides/peer-sync/#where-the-replaced-version-goes),
for `keep_replaced_for` and until the hub has it.

A file stays as it is, with the reason, when either of the two has changed since the last
index run, is offloaded or missing here, or is a database that a program has open, when the
two have the same size and modification time, which a sync takes for damage, and when
the hub doesn't have the original as it is here. The command then exits non-zero. On the
hub it refuses.

```
$ squirrel replace pictures cat.jpg
cat (edited on laptop, 29 December).jpg takes the place of cat.jpg
pictures → nas  status=success transferred=1 already_correct=0 errors=0 bytes=48210 run=41
```

| Flag | Default | Meaning |
|---|---|---|
| `--yes` | `false` | Replace more than one file. |

---

## squirrel query

**Look up the index by hash, path, or list duplicates/missing.**

```
squirrel query [<hash-or-path>]
```

Optional single positional — a 64-char hex BLAKE3 digest or a path. (A 64-char
hex string that also exists on disk, or contains a path separator, is treated as
a path.) Requires one of: `<hash>`, `<path>`, `--duplicates`, `--missing`, or
`--from`.

| Flag | Default | Meaning |
|---|---|---|
| `--duplicates` | `false` | List hashes that appear at more than one path. Rejects a positional argument. |
| `--missing` | `false` | List previously-indexed paths no longer on disk. Rejects a positional argument. |
| `--history` | `false` | When querying a path, also print the full content history at that path. (Path queries only.) |
| `--from` | — | Restrict results to rows whose content originates at this node. |

---

## squirrel runs

**List runs of every kind (most recent first).**

```
squirrel runs
```

Takes no arguments. Lists every kind of run — `index`, `sync`, `restore`,
`audit`, `offload` — not just index runs. (`squirrel verify` is recorded under
`audit`, not as a kind of its own.) See
[Runs & the audit trail](/squirrel/concepts/runs/).

| Flag | Default | Meaning |
|---|---|---|
| `--volume` | all | Filter to runs against this volume name. |
| `--limit` | `20` | Maximum number of runs to show (`0` for no limit). |
| `--failed` | `false` | Show only runs that need attention: `failed`, `refused`, `aborted`, or `partial`. |
| `--changes` | `false` | Hide clean no-op runs; show only runs that moved content or need attention. |

Under routine cadences most rows are no-ops (a pair checked, nothing to do).
`--changes` keys on the count of files a run actually changed, so it folds away
destination pushes and index runs too, not just peer-sync no-ops. Runs recorded
before that count existed are shown rather than silently folded — their change
count is genuinely unknown.

Once [`db restore`](#squirrel-db-restore) or [`restore --whole-computer --execute`](#restoring-a-whole-computer)
has installed the index from a backup, a line under the list names the backup it
was last installed from, whatever the flags above leave out: the day that backup
was taken, in UTC, or else the name of its file, and after `restore --whole-computer` the
destination it came from.

```
index restored from the backup of 21 December 2026, from nas (run 1798372800 on 27 December 2026)
```

### squirrel runs fail

**Mark a stuck running run as failed.**

A killed process's run [ends by
itself](/squirrel/concepts/runs/#runs-of-a-killed-process). This command is for
a run whose process hangs and can't be ended. Where the process of the run is
gone after all, it ends the run as `aborted`, which is what `squirrel runs`
already shows, and says so.

```
squirrel runs fail <id>
```

Exactly one positional — a run id. Only runs currently in status `running` may be
failed; it writes a `manual-fail` audit row and preserves the running row's
file count. No flags.

It refuses the run of an offload while its process works, because only the
offload's own process may end its run then. To stop one that hangs, end the
process first.

For a sync received from another machine, see [when a sync stops
halfway](/squirrel/guides/peer-sync/#when-a-sync-stops-halfway).

---

## squirrel volumes

**List known indexing volumes.**

```
squirrel volumes
```

Takes no arguments and has no flags. Output is `id<TAB>name<TAB>path` per line.

---

## squirrel restore

**Bring back a file, a folder or a whole computer.**

```
squirrel restore <volume> [path...]
squirrel restore --whole-computer --from <destination>
```

Without a path it brings back every path the index records as `present` or
`offloaded`, except
[offloaded files that were deleted elsewhere](/squirrel/guides/restore/#offloaded-files-that-were-deleted-elsewhere).
With paths it brings back [only those files and
folders](/squirrel/guides/restore/#single-files-and-folders), and replaces nothing
without `--in-place`. A restore of a whole folder that holds files needs the flag
too. A file indexed as `missing` comes back when its own path is named, from a
machine also when a folder above it is, and a path with no file to restore writes
nothing. See [Restoring](/squirrel/guides/restore/).
A [missing or empty folder](/squirrel/guides/restore/#a-missing-or-empty-folder)
is created and claimed first; one that holds files without a `.squirrel-volume`
marker is refused. A restore of a whole folder into its own place that starts and
doesn't end as a success leaves the folder
[waiting for it](/squirrel/guides/restore/#a-restore-that-didnt-finish): no file
there counts as missing and no deletion of it is sent.

[From a machine](/squirrel/guides/restore/#from-another-machine), a folder that
is new to this index gets every file that the machine holds for it, except the
[files beside a database](/squirrel/guides/peer-sync/#a-database-that-a-program-has-open). After
a whole-computer restore or `db restore` with an older copy of the index that holds a sync of
the folder to that machine, the machine's version of a path is also taken where it
came with a sync that the copy lost, unless an index run has since recorded other
content there. A file recorded as `missing` is taken only while it is still gone
from the volume's folder, also with `--to`, in content the index has never seen,
from a sync made after the index first saw the version it records.

From a machine, a named path also brings back
[files deleted there](/squirrel/guides/restore/#deleted-files-from-a-machine): a deleted
file, or a folder of which that machine has no file left.

A restore into the volume's folder is refused while an
[`offload`](#squirrel-offload) or another restore works in it. It moves each file
that it overwrites, and the `-wal`, `-shm` and `-journal` files beside it, to
`.squirrel-restore-history/run-<id>/`, and its report says how many. A `--to` that leads to that folder, also through a link, counts as the
folder. A restore into any other folder replaces no file: a path that holds other
content is named as failed, also by `--dry-run`, and the restore ends `partial`.

| Flag | Default | Meaning |
|---|---|---|
| `--from` | the volume's only `sync_to` entry | A destination, or a machine under `[nodes]`, to pull from. `--whole-computer` requires it and takes a destination only: bring a folder back from a machine without that flag. |
| `--to` | volume's declared path | Local target path. No file of another folder is replaced. |
| `--dry-run` | `false` | Preview what the restore would fetch without transferring. |
| `--in-place` | `false` | Replace files in the volume's folder. Needed to restore a whole folder that holds files. |
| `--whole-computer` | `false` | [Restore a whole computer](#restoring-a-whole-computer). |
| `--snapshot` | newest found | With `--whole-computer`: index snapshot filename to install, also one an older version wrote. Run without it to list what is there. |
| `--execute` | `false` | With `--whole-computer`: carry out the plan instead of only describing it. |
| `--yes` | `false` | With `--whole-computer`: answer every phase confirmation with yes, for a rehearsed restore. Without it each question takes one line of standard input. Anything typed other than a yes stops the restore as a success, and a missing answer ends it with an error. |
| `--force` | `false` | With `--whole-computer`: install the index although the new one forgets files it records as offloaded, or although that can't be checked. Another process that has the index open still refuses it. |

Flags that don't fit together are refused before anything is read: with
`--whole-computer` a folder or a file, `--to`, `--in-place` and `--dry-run`;
without it `--snapshot`, `--execute`, `--yes` and `--force`.

Every restored file is re-hashed to BLAKE3. A
[mirror](/squirrel/guides/restore/#mirrors) restore checks each path against the
index, and without one it walks the mirror and checks each file against the
mirror's receipts. A file that no receipt names counts as already correct when
the one at its path has the content of the mirror's.

### Restoring a whole computer

```
squirrel restore --whole-computer --from <destination>
```

The guided form of the [disaster runbook](/squirrel/guides/disasters/): it
sequences the three phases that must happen in order — install the index,
restore the volumes, re-pair the peers — and confirms each one. It decides
nothing on its own.

**It reports and stops by default.** Without `--execute` it discovers what the
destination holds, prints the full plan, and touches nothing, so it is safe to
run purely to find out what can be restored.

Phase 1 refuses, with `--force` too, while another squirrel process has the
index open: the agent, the dashboard, the [terminal interface](#squirrel-tui) or
any command. Stop or end them, then run the restore again. While phase 1 installs the
index, every other command refuses to open it and says why.

Phase 1 installs the index and is the only destructive step; it preserves any
existing index beside the new one rather than deleting it, and records the
install as an `audit` run **in the installed database** — the one it replaced
is no longer the trail anyone reads. It refuses, and leaves the index as it is,
when the current one can't be read, or when the new one would
[forget offloaded files](/squirrel/guides/disasters/#offloaded-files-the-new-index-would-forget)
that aren't on disk; with `--force` it lists those and asks once more. It also
asks first when a restore would put another version in place of an offloaded file
that is on disk again. Phase 2 creates missing folders, marks empty ones, and refuses
a folder that holds files without a marker or has another volume's marker, before
any volume is restored. It then runs an in-place
[`restore`](#squirrel-restore) per volume, offloaded files included, each with
its own run row. If one fails, the remaining volumes are still restored, the
command ends with an error naming those that failed, and phase 3 is skipped; fix
the cause and run the whole-computer restore again (see the
[disaster runbooks](/squirrel/guides/disasters/)). A volume that gets nothing back
ends the command the same way, unless the installed index records a successful
sync of it and no file of it. The error offers another index copy, as when
[two machines share a root](/squirrel/guides/disasters/#two-machines-on-one-root).
Phase 3 prints the [`agent cert`](#squirrel-agent) and
[`node pair`](#squirrel-node) commands; pairing needs both machines, so squirrel
names them rather than running them.

Before phase 1 installs the index, it removes the verification time from what
the index records about every destination and machine, the one restored from
included, so `offload` frees nothing on that proof. The plan and the end of the
run name each target that can prove a file, with the commands that
[renew it](/squirrel/guides/disasters/#renew-the-proof-before-you-offload). After
an index copy from before 26 September 2026, the run ends by pointing to the
[upgrading guide](/squirrel/guides/upgrading/) instead.

The plan and the end of the run list each volume that doesn't sync to the
destination and isn't on this machine, with the command that
[brings it back](/squirrel/guides/disasters/). Run those before you index, sync or
offload anything.

A failure in phase 1 or while claiming the folders stops the sequence there, and
so does an interrupt.

---

## squirrel destination

**Manage a destination's recorded state.**

On its own it prints help. See [Disaster runbooks](/squirrel/guides/disasters/).

### squirrel destination reset

**Forget a destination's recorded upload and durability state (audit-preserving).**

```
squirrel destination reset <destination>
```

One positional — the destination name. Clears the
`remote_objects`/`remote_packs`/`remote_paths` upload ledgers, the durability vector, and the push-freshness rows for the
destination, so the next sync treats it as fresh and re-uploads. The runs table
and the append-only durability advance log are preserved, and the reset is
recorded as an audit run; the remote bytes are untouched.

On a [mirror](/squirrel/layouts/mirror/), a volume's next sync is refused while
its folder there still holds files, with `--dry-run` too, because the index no
longer records them. The refusal says how to go on.

While the destination holds, or may hold,
[offloaded](/squirrel/guides/offloading/) files that nothing else is proven to
hold, the reset refuses, with `--yes` too, and names them and how to bring them
back. A mirror written by an
[older version](/squirrel/guides/upgrading/) keeps no record per file, so every
offloaded file of a folder pushed there counts. A copy on another machine
doesn't count; for a volume that syncs to one, the reset names the machine. A
record on another destination counts only where `offload` would accept it, keys
included, and the reset says when keys are why one doesn't. It also counts,
without refusing, the offloaded files that the destination has no record of and
no other destination is proven to hold. A file with a
[tombstone](#squirrel-tombstone) that counts is given up already and is not
listed. After a reset with `--forget-offloaded`, the output names the
`squirrel tombstone` command for the files it forgot.

A reset works while the agent, the dashboard or another command has the index
open. While an [offload](#squirrel-offload) of any folder, another reset, a
[`verify`](#squirrel-verify) of this destination or, on a
[mirror](/squirrel/layouts/mirror/), a [`sync`](#squirrel-sync) to it works, the
agent's included, `--yes` refuses and changes nothing: wait until that command
has ended, or end its process. A sync to an
[encrypted](/squirrel/layouts/packed/) destination doesn't
hold a reset back, so stop the agent first, or wait until such a sync has ended.
`--dry-run`, and a run without `--yes`, work beside them.

| Flag | Default | Meaning |
|---|---|---|
| `--yes` | `false` | Confirm the reset; required to actually clear state. |
| `--dry-run` | `false` | Print what would be cleared, and whether the reset would refuse, without changing anything. Lists every path of the offloaded files at risk; other runs list five per volume. |
| `--forget-offloaded` | `false` | Reset although the listed offloaded files are forgotten with it. |

Use it to recover a wrecked or repointed destination — see
[Resetting a wrecked destination](/squirrel/guides/disasters/#resetting-a-wrecked-destination).

---

## squirrel key

**Make the encryption key and check its recovery kit.**

An encrypted destination opens with the **key file**, `key.txt` beside the config
file. A copy of that file in a password manager is the **recovery kit**. When
both are lost, nothing encrypted can ever be opened. A new machine needs more
than the kit to reach the destination: see
[what to keep in your password manager](/squirrel/start/quickstart/#what-to-keep-in-your-password-manager).

The key file must lie outside every volume, since a volume copies all it holds
to its destinations. `key new` refuses to write one into a volume, and a sync of
a volume that holds one is refused and recorded as a refused run: move the
config and the key file out, and name the config with `--config` or
`SQUIRREL_CONFIG`. Every other command still works.

`status`, `key new` and `key check` say which keys the record, the key file and
the kit hold or lack, and never to move, replace or delete one.

On its own the command prints help.

### squirrel key new

**Make a key, and write it once its recovery kit is pasted back.**

```
squirrel key new
```

Takes no arguments, has no flags and runs only in a terminal. It shows the kit,
the whole new content of the key file, and waits for it to be pasted back from
the password manager: paste, then press Ctrl-D. The paste is not shown. The key
file is written, readable only by you, when the paste holds the same keys. A
different paste is asked for again; Ctrl-C gives up and writes nothing. The kit
stays in the terminal's scrollback, so clear it afterwards.

With a key file, the new key goes after the old ones. Store the new kit as a
new entry and keep the old ones.

It refuses while the key file can't be read or parsed, or lacks a key that a
[kit check](#squirrel-key-check) recorded. It looks again right before it
writes: when the key file changed or a key was recorded while it waited, it
writes nothing.

### squirrel key check

**Compare your recovery kit with the key file.**

```
squirrel key check
<your password manager's tool> | squirrel key check
```

Takes no arguments and has no flags. It reads the kit from standard input, a
terminal (paste, then Ctrl-D) or a pipe, and names a key either side lacks, and
a different first key (it names every file) or last key (it encrypts every new
one). Comments, blank lines, spaces around a line and line ends don't count, but
a comment that holds a key and a key that appears twice are refused.

A match is recorded as an `audit` run whose `kit-check` note lists every *key
fingerprint*: 16 hex digits of the BLAKE3 hash of the public half. The newest
note is what squirrel expects a key file to hold. A mismatch records nothing and
exits with an error.

| What there is | What it says |
|---|---|
| A match, and a recorded key is in neither | Names it. Only a copy that holds it opens what was encrypted with it. |
| A mismatch | Marks the keys an earlier check recorded. Keep both. Copy what the key file lacks into it, in the order the keys were created, then check it as a new kit. |
| Nothing pasted, and the key file lacks a recorded key | Copy it in from a kit that holds it. If none does, check a new copy of the key file, which records the key as lost. |
| The key file can't be read, or links to a disk that isn't there | Make it readable, or connect the disk. |
| The key file doesn't parse | Keep a copy outside every volume and correct the named line. Take it out only if that fails. |
| No key file, or one without any key | Save the kit as `key.txt`, readable only by you. If it lacks a recorded key, look for a copy that holds it first. |
| The same, Ctrl-D with nothing pasted | Records that there is no kit either. `squirrel key new` then works again; push to an empty root. |
| A pipe gives nothing | Records nothing: the tool that feeds the pipe may have failed. |

---

## squirrel config

**Inspect the squirrel configuration.**

On its own it prints help.

### squirrel config check

**Parse and resolve the config, stat its paths, and report what it declares.**

```
squirrel config check
```

Takes no arguments and has no flags. The first command to run after writing or
editing a config: it reads the *config file*, not the database, so a declared
but never-indexed volume still shows up. Each volume, destination, and node is
stated with its resolved path and an `ok` or a flagged problem, and the summary
line affirms what was found. It fails for a config named with `--config` or
`SQUIRREL_CONFIG` that sets no `db`, unless `--db` is given.

```
config: ~/.squirrel/config.toml

volumes (1)
  ok    docs  /home/you/Documents
destinations (1)
  ok    nas  local mirror
nodes (0)

1 volumes, 1 destinations, 0 nodes — all resolvable
```

With a key file or an encrypted destination, a `key file` section says `ok`, or
warns that the file holds no key, can't be read or parsed, or can be read by
other users.

Nodes report their endpoint. Whether a peer answers is a sync-time question,
not one a read-only check can settle — the same way a destination's remote
reachability is left to the sync that needs it.

Each name in `offload_requires` gets a line too. A name that isn't in the
volume's `sync_to` is a warning: this machine doesn't sync the volume there, so
[`offload`](#squirrel-offload) frees nothing new on it. Add the name to `sync_to`,
or take it out of `offload_requires`. A name that the config declares neither as a
destination nor as a node can't go into `sync_to`: declare it, or take it out. A
warning leaves the exit code at zero.

In a config with an `[agent]` block and a folder with `offload_requires`, a
destination also gets a warning when its
[`verify_warn_after`](/squirrel/reference/configuration/#pack-size-and-verify-cadence) is shorter
than the time between two checks, so that `status` would turn amber before the
next check is due.

---

## squirrel node

**Manage peer node relationships.**

On its own it prints help. See [Peer sync](/squirrel/guides/peer-sync/).

### squirrel node pair

**Emit matching config halves (tokens, endpoints, fingerprints) for a peer relationship.**

```
squirrel node pair <peer>
```

Exactly one positional — the peer's node name. A single peer relationship needs
four token bindings across two machines' config files, each side's
`[agent.auth.peers.X]` matching the other side's `[nodes.Y].auth.bearer`.
Writing those by hand is the most error-prone part of bootstrap, and nothing
catches a mismatch until a sync fails with `401`. This generates both halves so
they match by construction.

| Flag | Default | Meaning |
|---|---|---|
| `--local-endpoint` | — | This node's agent endpoint as the peer dials it (e.g. `https://nas.home:8443`). |
| `--peer-endpoint` | — | The peer's agent endpoint. |
| `--peer-fingerprint` | — | The peer's TLS cert fingerprint (`sha256:…`), as printed by [`agent cert`](#squirrel-agent-cert). |

It **emits** config; it never edits a file. Paste each half into the machine it
names.

---

## squirrel db

**SQLite index hygiene: backup, integrity check, restore.**

Parent command; prints help with no subcommand. See
[Index snapshots](/squirrel/configuration/index-snapshots/).

Each subcommand stops on a config file it can't read: one that doesn't parse, or
a missing one that `--config` or `SQUIRREL_CONFIG` names. On a machine without
any config they work on the default index.

### squirrel db backup

**Write a consistent online snapshot of the index database.**

```
squirrel db backup
```

| Flag | Default | Meaning |
|---|---|---|
| `--to` | `backups/index-<ISO8601>.db` beside the index | Snapshot destination path. |
| `--keep` | `0` | After writing, rotate the backups directory to keep at most N snapshots (`0` = no rotation). |

### squirrel db check

**Check the index database and its folder hashes.**

```
squirrel db check
```

No flags. It runs `PRAGMA integrity_check`, then derives the hash of every folder
again from the rows below it and compares it with the stored one, without reading
your folders. Prints `ok` when clean; otherwise prints each issue, or each folder
hash that differs, and exits non-zero.

A [peer sync](/squirrel/guides/peer-sync/) leaves the hashes of the folders it
writes into, and of the folders above them, unknown until it ends. When the
receiving agent is stopped before that, they stay unknown until the next sync of
the volume calculates them. The check passes over an unknown hash.

### squirrel db restore

**Replace the live index database with a previously taken snapshot.**

```
squirrel db restore <snapshot>
```

Exactly one positional — the snapshot path. Refuses if the snapshot path equals
the live DB path, or if a newer version of squirrel wrote the snapshot. A
snapshot of an older version is brought up to date in the installed copy.

It refuses, with `--force` too, while another squirrel process has the index
open: the [agent](#squirrel-agent), the dashboard, the
[terminal interface](#squirrel-tui) or any command. Stop or end them, then run it
again. While it installs the snapshot, every other command refuses to open the
index and says why. Where the index path is a symbolic link, it replaces the file
the link points to and keeps the link.

A `db restore` or a whole-computer restore that is killed leaves the old index or the new one at
the index path. On a disk without hard links, or where the old index can't be
read, it can leave none there. The next command would then start an empty one, so
first rename the `.pre-restore-<number>` files with the highest number back to
the index's own name. If a command already made an empty index, first move it
out of the way, together with any `-wal` and `-shm` file beside it. A kill can
also leave an `….incoming-<number>` file beside the index, which nothing needs.

It also refuses when the snapshot forgets
[offloaded](#squirrel-offload) files that aren't on disk, as
[`restore --whole-computer`](#restoring-a-whole-computer) does. It lists them with the commands that bring
them back and changes nothing. It refuses too when the current index can't be
read, since its offloaded files can't be checked then.

It is a repair command: with `--db` naming the index, it goes on when the config
can't be read, and says so on stderr. Without `--db` it stops and changes
nothing.

It installs a copy of the snapshot with the verification time removed from
everything it records about destinations and machines, as
[`restore --whole-computer`](#restoring-a-whole-computer) does, so `offload` frees nothing until
`squirrel verify` and `squirrel sync` renew them. For a snapshot from before 26
September 2026, it points to the [upgrading guide](/squirrel/guides/upgrading/)
instead. It records an audit run in the index it installs, so
[`status`](#squirrel-status) reads the same as after a whole-computer restore. The file you pass
stays as it is.

| Flag | Default | Meaning |
|---|---|---|
| `--force` | `false` | Replace the index although the snapshot forgets offloaded files that aren't on disk, or although that can't be checked. It lists what it forgets. Another process that has the index open still refuses it. |

After `--force`, a file [offloaded](#squirrel-offload) after the snapshot was
taken is `present` in the installed index and gone from disk. The next index
records it as `missing`, and `restore` then leaves it out. So before the next
`squirrel index`, `squirrel sync` or agent start, run `squirrel restore <volume> --from <destination> --in-place` for each
volume. It puts the snapshot's version of a file over a newer one, which it keeps
under `.squirrel-restore-history/`.

For a volume that syncs to a machine, also run
`squirrel restore <volume> --from <machine> --in-place`, then
`squirrel index <volume>`, before the next sync to that machine. Without that,
files changed since the snapshot can end up
[twice](/squirrel/guides/peer-sync/#after-an-older-index-was-installed). That restore also
replaces edits which no sync has carried yet, and keeps them under
`.squirrel-restore-history/`. The audit run that
`db restore` records takes its
[number from the clock](/squirrel/concepts/runs/#run-numbers), so the next sync
is accepted.

### squirrel db schema

**Print the index database's DDL (tables, indexes, triggers).**

```
squirrel db schema
```

No flags. Opens the DB (running the normal migration chain first), then prints
the flattened DDL.

---

## squirrel tui

**Open the interactive terminal UI.**

```
squirrel tui
```

No arguments, no flags. Always opens the TUI regardless of TTY state. It reads
the config file again at each refresh of the dashboard. See
[Terminal UI](/squirrel/guides/tui/).

---

## squirrel agent

**Run the squirrel agent (HTTP server + cadence-driven index/sync).**

```
squirrel agent
```

No arguments, no flags. Requires an `[agent]` block in config. See
[The agent](/squirrel/guides/agent/).

A machine that only runs cadences and never receives from a peer does not need a
listener: omit `listen` and the agent runs listener-less, with no HTTP surface
and no auth token to configure.

[One agent runs on an index](/squirrel/guides/agent/#one-agent-per-index): a
second one exits with an error and changes nothing.

### squirrel agent cert

**Generate the agent's self-signed TLS cert+key and print its `sha256:` pin.**

```
squirrel agent cert
```

No positionals. Writes the cert and key to the paths in `[agent.tls]` and prints
the fingerprint peers must pin — the same `sha256:<hex>` string
[`node pair`](#squirrel-node-pair) takes as `--peer-fingerprint`. Certificate
pinning is the documented trust anchor between agents; this removes the openssl
incantations that used to be the only way to produce its ingredients.

| Flag | Default | Meaning |
|---|---|---|
| `--force` | `false` | Overwrite an existing cert/key. This changes the fingerprint — **every peer must re-pin**. |

---

## squirrel version

**Print the squirrel version and build information.**

```
squirrel version
```

No arguments, no flags. Prints the release, commit, build time, Go version, and
platform, so you can confirm which build a machine is running:

```
squirrel v1.2.3
  commit:   a1b2c3d
  built:    2026-07-24T10:00:00Z
  go:       go1.26.1
  platform: linux/amd64
```

A source build reports `0.0.0-dev` — the version is stamped only into released
binaries. The agent reports the same string on `GET /v1/health`.
