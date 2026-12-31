---
title: Disaster runbooks
description: Restore a whole computer with `squirrel restore --whole-computer`, reset a wrecked destination, rebuild a machine from its hub, and the mechanisms underneath — mirror restore, index-snapshot restore, and getting files back without squirrel.
---

Every way back from a disaster in squirrel is deliberately an **explicit,
human-driven act** — never something the agent does on a cadence. Each one
preserves the audit trail: the runs table is never pruned, and no history is
overwritten without an opt-in operator command. This page collects them.

## Resetting a wrecked destination

`squirrel destination reset <name>` forgets everything the index records about
a destination's remote state — its per-content, per-pack and per-mirror-path
upload ledgers, its live durability vector, and its push-freshness maxima — so
the next sync treats the destination as fresh and re-uploads.

Use it when a destination's recorded state no longer matches reality and a sync
refuses to proceed. The classic case: a destination was wiped, or an existing
destination name now points at a fresh `root`, and the format guard refuses — its
recorded history under that destination name expects an
[encrypted](/squirrel/layouts/packed/) placement map or a
[mirror](/squirrel/layouts/mirror/)'s receipt that is no longer there, or a
push to an encrypted destination [looks for](/squirrel/layouts/packed/#what-a-push-sends) an object or
pack it records and doesn't find it.
Before this verb, the only escape was hand-editing SQLite or
renaming the destination across every machine's config.

A reset gives the record up, so keep it when you can: put the right root or the
missing files back and run `squirrel verify <destination>`. When that can't be
done, run `squirrel destination reset <destination>`, which names the offloaded
files, removed here to free up space, to restore first, with the commands. Then sync each volume with `--init`.

```sh
squirrel destination reset offsite --dry-run   # preview what would clear
squirrel destination reset offsite --yes       # actually clear it
```

After a reset, sync every volume with `--init` to a new root, or to one whose
files you moved away: they start from the beginning, in any order. A first sync
that died midway can just be run again. `squirrel verify <destination>` works as
soon as one volume has synced again, and checks what was sent since the reset.

It is a **change** command, so it is weighty by design: it prints what it will
clear, and refuses without `--yes` (or a `--dry-run` preview).

### What is and isn't cleared

Cleared (derived state only):

- `remote_objects`, `remote_packs` and `remote_paths` — the upload ledgers.
- the destination's durability vector and push-freshness rows.

Preserved (the audit trail):

- the **runs** table — every past sync, verify, and audit stays; the reset is
  itself recorded as a new audit run.
- the append-only **durability advance log** — the record of what was ever
  asserted durable survives.
- the **content and files** rows — squirrel never loses track of content.

The **stored bytes are not touched** — reset only clears squirrel's *record*.
If you want the destination genuinely empty, reset first, because the reset names
the offloaded files that exist only there, and only then move the files at its
root away or point at a new one. The format guard then recognises the fresh start
on its own and the next sync re-uploads from scratch. An
[encrypted](/squirrel/layouts/packed/#what-a-push-sends) destination needs no new
root: the next sync records every present file again on the root as it is.

A [mirror](/squirrel/layouts/mirror/) does need it. After a reset, squirrel no
longer knows the files there, so a volume's sync is refused while its folder
still holds any, and moves and writes none of them. Move everything in the folder
except `.squirrel-volume` away, hidden folders too, and sync again.
`squirrel status` doesn't show a volume green until it has synced again: it reads
`never-synced`, unless an alarm or the last sync has a word of its own, such as
`refused` or `failed`.

A sync sends only files that are on this machine, so a reset would forget the
[offloaded](/squirrel/guides/offloading/) ones: no sync would send them again,
and `verify` would no longer check their copies on this destination. The reset
therefore refuses, with `--yes` too, and changes nothing while the index records
offloaded files on this destination that nothing else is proven to hold. It
prints how many, their size, their volumes and the first paths, and the commands
that restore them; `--dry-run` prints every path. A file replaced by a new one at the same path isn't named,
like other old versions. Something else holds a file when one of these is true:

- a file on this machine has the same content, and is still on disk with the size
  and modification time the index recorded. A file that waits in `.squirrel-history`
  to be removed doesn't count;
- another configured destination has a verified record of it that `offload`
  would accept: for an encrypted copy only while the key file and the last kit
  check hold every key it needs. When keys are why a copy doesn't count, the
  reset says so and what to do.

A copy on another machine doesn't count here, also when the offload relied on it.
When a named volume syncs to a machine under `[nodes]`, the reset names that
machine. Check that it has the files and then go on with `--forget-offloaded`, or
restore them first. The flag gives up the named files of every volume, so add it
only when each of them can't be restored or is checked to be on another machine.

A destination that can't be reached still counts as a holder, so run
`squirrel verify` on the other destinations first. The reset also counts, without
refusing, the offloaded files that this destination has no record of and no other
destination is proven to hold, such as those recorded under the name it had
before a rename. It changes nothing for them.

A mirror written by an [older version](/squirrel/guides/upgrading/) keeps no
record per file. There, every offloaded file of a folder pushed to the
destination may be on it, so the reset refuses over those too.

To keep the files, run `squirrel index` on the volume first, so that the restore
doesn't replace a file edited since the last index. Then restore them, index
again, and run the reset again. The restore needs the config to name the type,
root and format that hold them, and the volume's folder to be there: mount it or
put it back first. When the folder is lost, restore to a new one with `--to`,
move that to the volume's path, in place of any empty folder there, and only
then run `squirrel index`. `--forget-offloaded` resets without restoring. Keep
the old root then, because it may hold the only copy of a file: move it away or
use a new root. `--dry-run` lists every one of the files without changing
anything.

No sync sends a recorded object or pack again, so an alarm over a damaged
or missing one takes the right bytes put back, or a reset. Both ways, and what to
restore before a reset, are in
[Repairing a lost object or pack](/squirrel/guides/verification/#repairing-a-lost-object-or-pack).

:::note[Stop the agent first]
A running agent may start a sync at any moment. On a mirror the reset refuses
until that sync has ended. On an encrypted destination the
reset goes through beside it. Nothing is lost — a re-upload is idempotent — but
pausing the agent keeps the audit trail legible.
:::

## Rebuilding a machine from its hub

When a machine that syncs to a hub dies, which is the most likely disaster, the
hub gives its folders back. The replacement fetches them over the connection a
sync uses, so it needs no open port. The steps, for `laptop` and its hub `nas`
from the [reference setup](/squirrel/reference/configuration/):

1. **Install squirrel, and don't start the agent yet.**
2. **Put the config back**, with its secrets. `node_name` has to be the old
   name, `laptop`: a config without the key takes the computer's hostname. If
   the token to the hub is lost, make a new one with
   [`squirrel node pair nas`](/squirrel/reference/cli/#squirrel-node-pair), paste
   each half where it says, and restart the agent on `nas`.
3. **Index each folder that already holds files**, even only a `.DS_Store`, with
   `squirrel index <folder>`. This claims the folder for squirrel.
4. **Bring the files back**, folder by folder:

   ```sh
   squirrel restore photos --from nas --in-place
   squirrel restore docs   --from nas --in-place
   ```

5. **Record them and sync**, then start the agent:

   ```sh
   squirrel index photos
   squirrel index docs
   squirrel sync
   ```

Keep that order. At first a sync is refused, because `nas` has seen higher run
numbers from `laptop` than the new index holds. The first restore that reaches
`nas` gives its run a number
[from the clock](/squirrel/concepts/runs/#run-numbers), and from then on a sync
of **every** folder goes through, also of a folder that isn't restored yet. So
restore all folders completely before the first sync. Otherwise an older file on
the new disk replaces the newer one on `nas`, where the newer one stays in
`.squirrel-history`.

[`restore --from`](/squirrel/guides/restore/#from-another-machine) checks every
file against its BLAKE3 before it puts it in place. After an interruption, run
the same command again before you sync: it fetches what is still missing. Once
the folder has synced, a repeated restore leaves the files of other machines out
and warns about them. It brings back everything `nas` has for the folder:

- the files that the old laptop offloaded, so the new disk needs room for them
  too;
- the files that other machines sent to `nas`, and the files that were deleted on
  `laptop` after its last sync. Files deleted before it stay away, in the history of `nas`;
- its version of a file that the new folder already holds under that name with
  other content. The one on disk moves to `.squirrel-restore-history/run-<id>/`.

A file `nas` can't send, because it is gone or changed on its disk or `nas`
offloaded it, is named, and the command doesn't end as a success. For a file that
`nas` offloaded, restore the folder on `nas` from a destination, index it there, and
run the command again. Files that the index of `nas` records as `missing` are
only counted.

:::caution[A token reads every folder of the hub]
Every machine with a token can list and read every folder of the hub. When a
laptop is stolen, remove its token from the hub's config
(`[agent.auth.peers.laptop]`, or change `agent.auth.token` if it used that one)
and restart the hub's agent.
:::

## When the hub dies: `squirrel restore --whole-computer`

The mechanisms below all work on their own, but assembling them in the right
order is the hard part — and a wrong order is expensive. Restoring volumes
before the catalog means restoring with nothing to verify against; re-pairing
peers before the index is back means a peer syncing into an empty node.

[`squirrel restore --whole-computer`](/squirrel/reference/cli/#restoring-a-whole-computer)
sequences them.

On the new machine, install squirrel, don't start the agent yet, and put your
config file back, together with
[what it takes to reach the destination](/squirrel/start/quickstart/#what-to-keep-in-your-password-manager).

An [encrypted](/squirrel/layouts/encrypted/) destination needs its key file
too. Save the newest
[recovery kit](/squirrel/layouts/encrypted/#the-key-file-and-the-kit) from your
password manager as `key.txt` beside the config, readable only by you
(`chmod 600`). Without it the restore stops:

```
Error: destination "cloudbox" is encrypted and there is no key file: …
```

With an older kit, saved before a newer key was added, the restore still lists the
snapshots. `--execute` then refuses the newest one and names the older ones that
open, if the destination still keeps one, for you to pass with `--snapshot`.
Files written with the newer key stay closed, and later pushes use the old key.
Without squirrel, see
[Getting files back without squirrel](/squirrel/layouts/encrypted/#getting-files-back-without-squirrel).

An index copy that an older version left is brought up to date as it is
installed. [Upgrading](/squirrel/guides/upgrading/#if-this-computer-is-lost-on-the-way)
says how to go on from there.

Point the restore at a destination that carried this machine's syncs:

```
squirrel restore --whole-computer --from cloudbox
```

That **touches nothing**. It lists the [index snapshots](/squirrel/configuration/index-snapshots/)
the destination holds and how old each is, then prints the whole plan — which
snapshot it would install, which volumes it would restore, which peers need
re-pairing — and stops. Run it as often as you like while deciding.

When the plan is right, mount the disks your volumes live on, and stop the agent
and the terminal interface: `restore --whole-computer --execute` and `db restore`
refuse, with `--force` too, while anything else has the index open. Then run:

```
squirrel restore --whole-computer --from cloudbox --execute
```

Each phase asks before it acts:

1. **Install the index.** Fetches the snapshot (the newest unless you pass
   `--snapshot`) and makes it the live index. Any existing index is preserved
   beside it, never deleted. The install is recorded as an `audit` run *in the
   installed database* — the one it replaced has stopped being the trail anyone
   reads, so that is the only place the record survives. It
   [refuses to forget offloaded files](#offloaded-files-the-new-index-would-forget),
   and asks before it replaces one that is on disk.
2. **Restore the volumes.** Every file the installed index records as present
   or offloaded comes back. First every volume's folder is claimed: a missing
   one is created, and an empty one gets its `.squirrel-volume` marker. A folder
   that holds files without a marker, or carries another volume's marker, stops
   the phase before any volume is restored; move those files elsewhere and run
   the same command again. Then each volume gets an
   [in-place `restore`](/squirrel/guides/restore/), verified against the index
   from phase 1, with its own run row. In a folder that already holds the
   volume's files, files that differ are replaced, also edits which no sync has
   carried yet. The old versions move to `.squirrel-restore-history/run-<id>/`,
   and each report says how many. A folder comes back only at the path the index
   has, which no command changes. To have it elsewhere, as on a new machine whose
   disks have other paths, leave `path` as it was, create the new folder, and make
   the old path a link to it with the `ln -s` command the refusal prints. Create
   the folder above the old path first if it is missing.
3. **Re-pair the peers.** Squirrel prints the [`agent cert`](/squirrel/reference/cli/#squirrel-agent)
   and [`node pair`](/squirrel/reference/cli/#squirrel-node) commands for each
   peer. Pairing writes to *both* machines and needs the peer reachable and
   consenting, so this side names the commands rather than running them. A new
   hub has no TLS certificate: run `squirrel agent cert` on it and put the new
   `sha256:` line into each laptop's config, also where nothing is printed, as on
   a hub without `[nodes]`.

The plan and the end of the run also list each volume that doesn't sync to the
destination and isn't on this machine, with
`squirrel restore --whole-computer --from <destination> --execute` for it. Run
these right after this restore, before you index, sync or offload anything, because each one
replaces the index, and keep the agent stopped until then. Only the index a
destination's own pushes uploaded is as new as what that destination holds, so a
`restore` with the index just installed can leave files behind.

A second `restore --whole-computer` replaces the index and keeps the replaced one
beside it. If
the first destination is a mirror, `sync` can then refuse it, when its last push
came after the second index was uploaded. The refusal names the command that
fixes this, and the volumes restored already stay as they are.

A problem in phase 1, or a folder that cannot be claimed, stops the sequence
and says why. A volume whose restore fails does not hold up the others:
the restore goes on with the remaining volumes, then names the ones that failed and
skips phase 3. Fix the cause and run the same command again: it finishes the restore.
A volume that gets nothing back is named the same way when the installed index
[doesn't know it](#two-machines-on-one-root) or records its files as deleted, and
the error offers another index copy of it.
Interrupting the restore stops it at once, except at a `[y/N]` prompt, where it
stops only after you press Enter.

Once phase 2 has claimed the folders, each of them
[waits for its restore](/squirrel/guides/restore/#a-restore-that-didnt-finish)
until that ends: it counts no file as missing and passes on no deletion, so the
agent can run, and `squirrel status` names it. A run that ends earlier, at a
`[y/N]` prompt or at a folder it can't claim, leaves the folders as they were.
Keep the agent stopped until you have run it through, and don't run
`squirrel index` and then `squirrel sync`; the agent does both on its own. That
records the files not yet restored as missing and uploads that index, and the
restore then leaves them out. If that happened, pass `--snapshot` with a snapshot
taken before the failed run, while the destination still holds one.

A file that the destination lacks or has only damaged doesn't keep a volume
waiting: its restore names it and ends in an error. A file you gave a
[tombstone](/squirrel/reference/cli/#squirrel-tombstone) is one. Once the errors
name only such files, run `squirrel index` and the commands of phase 3 yourself,
then [renew the proof](#renew-the-proof-before-you-offload).

### Offloaded files the new index would forget

A file [offloaded](/squirrel/guides/offloading/) since the fetched index copy was
taken may be known only to the current index. So before phase 1 replaces an
index, it compares the two. An offloaded file is safe when one of these is true:

- it is on disk again at its path, with the size and modification time the index
  recorded, or with the same content, and this restore puts no other version of
  it in place;
- the new index records it as offloaded too;
- this restore brings it back: the new index records it as present, in a volume
  being restored, and as uploaded to the destination you restore from.

For a file that is none of these and isn't on disk, the restore changes nothing and
ends with an error that names the volumes, the first files and the command that
brings them back:

```sh
squirrel restore photos --from cloudbox --in-place
```

If a volume's folder isn't in place, mount its disk or put the folder back first.
The restore replaces a file edited since the last index, and keeps the edited one
under `.squirrel-restore-history/`. Then run the whole-computer restore again. For files that
can't be restored, or don't fit on the disk, add `--force`: it lists them, keeps
the replaced index beside the new one, and asks once more (`--yes` answers that
too). `--force` also replaces an index that can't be read, and says that its
offloaded files weren't checked.

When an offloaded file is on disk again and the new index has another version of
it, in a volume being restored, the restore lists it and asks before changing
anything, with or without `--force`. On yes, that version takes its place and the
one on disk moves to `.squirrel-restore-history/`.

An offloaded file whose path got a new file afterwards isn't part of this check, like
other old versions: `restore` can't bring it back, and the replaced index kept
beside the new one still records it.

### Two machines on one root

Two machines can push to one destination `root` when each pushes its own folders.
A root per machine is simpler. With a shared one:

- Both count their runs from 1, so an encrypted push can fail on a placement map the
  other machine wrote. Run it again until a number is free.
- One index copy knows one machine's folders. With both machines' folders in the
  config, `restore --whole-computer` installs the newest copy and restores what it knows. A folder
  that got nothing back, and that the copy records no successful sync of, is named
  in an error, with the command that installs that folder's own newest index copy.
  That second run restores it, and names the first machine's folder: its
  files stay on disk from the first run.
- On a mirror both folders come back at once, because a restore reads the mirrored
  files when the index has no record of them.
- Afterwards a sync of one of the folders to the shared root is refused, and the
  message names both ways out.

### Renew the proof before you offload

The installed index is as old as the snapshot, so what it records about a
destination or a machine may no longer be true, the destination you restore from
included. Before it installs the index, the restore removes the verification time
from all of those records. The records and their checksums stay, but until you
renew them [`offload`](/squirrel/guides/offloading/) frees no file and `status`
reads no target as durable. The plan and the end of the run name each one. After
an index copy from before 26 September 2026, the run ends by pointing to the
[upgrading guide](/squirrel/guides/upgrading/) instead: follow that. Once
every volume is restored, renew them:

| Target | Run |
|---|---|
| a machine under `[nodes]` | `squirrel restore <folder> --from <name> --in-place`, `squirrel index <folder>`, then `squirrel sync --to <name>` |
| an encrypted destination or a mirror | `squirrel verify <name>`, then `squirrel sync --to <name>` |

`status` also stays amber until a `squirrel verify <name>` has finished for each
destination the installed index had a push to and records a copy on, even for a
folder whose files are all offloaded. A `sync` doesn't end that.

[`squirrel runs`](/squirrel/reference/cli/#squirrel-runs) keeps naming the backup
the index came from under its list, also once all of this is renewed.

A loss that a `verify clear-alarm` or a tombstone ended the alarm of, on an
object, a pack or a mirror copy, counts as new again: one that is still gone raises the alarm. `squirrel verify
clear-alarm <name>` ends it once the `verify` above has named it again.

Every [tombstone](/squirrel/reference/cli/#squirrel-tombstone) ends too. Until
you renew, an offloaded file can count as having no proven copy: a `verify` of a
disk that holds it ends that, as does its machine's row above. A file you had
accepted as gone then needs its tombstone again.

For a machine, keep that order. It may hold newer versions than the installed
index, and a sync without the restore and the index first can leave you with
[two versions](/squirrel/guides/peer-sync/#after-an-older-index-was-installed) of a file. Where the index copy holds a sync of the folder to that machine, the
restore brings back the versions that syncs since the copy took there, also after
an undo or two swapped files. A file that an index run has recorded as `missing`
comes back only in content that index never held, and naming it brings back what
the machine has. A file that you set back to exactly the installed index's
version before the restore looks unchanged to that index, so the machine's
version replaces it and yours moves to `.squirrel-restore-history/`. Where
another machine or the machine itself put other content at a path, or the copy was
taken before the folder's first sync to the machine, the restore takes the index's
version and [warns](/squirrel/guides/restore/#from-another-machine): copy what you
want from the machine's disk before you run `squirrel index`.

`verify` checks everything the index records on the destination. It reads copies
on a local disk back in full, and the copies of an sftp mirror too where the
index records no fingerprint the server can check. The `sync` after it sends the
files the index has no record of there, writes again a mirror copy that `verify`
found gone or changed, and records the volume as held. An encrypted destination
that lost an object or a pack refuses that sync: put the files back, or
[reset the destination](#resetting-a-wrecked-destination). If `verify` finds
something, run it again after the sync.

An encrypted sftp destination needs a server that runs `sha256sum`. Without it
the files are `unchecked` and stay unproven, also after a sync: give the server
the command back and run `verify` again.

Two things it deliberately will not do. It **refuses a peer node as `--from`**:
a machine that lost its folders gets them back from its hub with
[`restore --from`](#rebuilding-a-machine-from-its-hub). And it never goes on
without an answer: each question takes one line of standard input, and a
question without one ends the restore with an error. Anything typed other than a
yes stops it as a success. `--yes` answers them all, for a rehearsed restore.

## The mechanisms underneath

`restore --whole-computer` drives the first two. They remain first-class on their own, and are the right
answer when you want one piece rather than the sequence — or when the
destination carries bytes but no catalog to restore the index from.

### Mirror restore

For a [mirror](/squirrel/layouts/mirror/) destination,
[`squirrel restore`](/squirrel/guides/restore/) pulls the volume back
byte-for-byte, checking every file against the index's BLAKE3, or against the
mirror's receipts without an index.

### Restoring the index too

squirrel rides an [index snapshot](/squirrel/configuration/index-snapshots/)
along to its destinations under `.squirrel-index/`. When the hub itself dies,
a destination holds the data *and* the index that explains it — fetch the
ride-along snapshot and swap it in as the live index with
[`squirrel db restore`](/squirrel/reference/cli/#squirrel-db). `runs` and `query`
answer immediately against the restored catalog.

`db restore` installs a copy of the snapshot with its proof withdrawn and the
install recorded as a run, as `restore --whole-computer` does, so `status` reads the same
afterwards. It leaves your file as it is.
[Renew the proof](#renew-the-proof-before-you-offload) before you offload.

`db restore` refuses a snapshot that forgets files
[offloaded](/squirrel/guides/offloading/) after it was taken, and names the
commands that bring them back. With `--force` it installs the snapshot all the
same, and such a file is `present` in it and gone from disk. Bring it back with
`squirrel restore <volume> --from <destination> --in-place` before the next
`squirrel index`, `squirrel sync` or agent start, which would record it as
`missing`, and the restore would then leave it out.

### Without squirrel

A [mirror](/squirrel/layouts/mirror/) holds your files at their own paths, so any
tool can copy them back. An encrypted destination opens with your recovery kit
and standard tools, by
[these steps](/squirrel/layouts/encrypted/#getting-files-back-without-squirrel).

