---
title: Offloading
description: Delete local bytes only after proving the content is durable on every required target. Never a blind delete.
---

`squirrel offload` deletes the **local** copy of files whose content is provably
stored on every target the volume's offload policy requires — never a blind
delete. Right before it deletes, it looks at those targets. A file it deleted here is an
**offloaded** file: removed here to free up space, and held by those targets. Your other
machines keep it. A file that you delete yourself is
[deleted there too](/squirrel/guides/peer-sync/#deleted-files).

```sh
squirrel offload pictures 2019/             # a subtree
squirrel offload pictures --older-than 90d  # by age (indexed mtime)
squirrel offload pictures . --dry-run       # report the gate decisions, delete nothing
```

Selectors are volume-relative paths/prefixes plus `--older-than` (combinable);
selecting the whole volume takes an explicit `.`. At least one selector is
required. A file that changed in the last seven days
[stays](#a-file-that-changed-lately-stays).

## The offload policy

```toml
[volumes.pictures]
path                     = "~/Pictures"
sync_to                  = ["usbdisk", "offsite"]
offload_requires         = ["usbdisk", "offsite"]
offload_max_evidence_age = "720h"   # optional; default disabled
```

`offload_requires` is the explicit per-volume policy: every named target's
recorded durability must cover a file's content before its bytes may go. **A
volume without the key refuses to offload entirely.** The names share the flat
destination/node namespace that `sync_to` uses.

## A file that changed lately stays

```toml
[volumes.pictures]
offload_min_age = "168h"   # the default; "0s" frees a file of any age
```

`offload` leaves a file that changed in the last seven days. A program may still
have such a file open. What it writes after `offload` removed the file is lost
without an error. A file that nobody has touched for a week is rarely open.

The age is the modification time in the index. So a file that you copied in today
with an old time counts as old, and a time in the future counts as new. `offload`
judges the age first and asks nothing else about a file that it leaves. So a dry
run does not say whether that file is durable. The report counts these files:

```
1 file left: changed less than 7d ago, or dated in the future (offload_min_age)
      next: --older-than 1m frees what changed more than a minute ago; offload_min_age = "0s" under the volume frees any age
```

`--older-than` takes the place of the setting, in both directions:
`--older-than 1h` frees a file that changed two hours ago, also one that you name.
`--per-file` lists the files that stay.

One limit is left: a file that last changed more than a week ago, and that a
program has open and writes to for the first time after `offload`, loses what is
written.

## Only this machine's own proof counts

A file is offloaded on proof this machine recorded itself: its own syncs to a target
and its own verify passes over it. So name targets that this machine syncs to,
either a destination or a peer node that received the files from here. The proof
also has to fit what the name is in the config now: a destination passes only on
records of its own uploads and any other name only on a peer sync, so a name that
changes from one to the other refuses until the next sync to it.

The record says that the target held the file once. The file may be gone there
since, so right before it frees anything offload also
[looks at each required destination](#a-required-destination-is-looked-at) and
[asks each required node](#a-required-node-is-asked).

Each record carries the time it was verified. An index upgraded from an earlier
version holds records without one, and those count for nothing: nothing says
whether this machine wrote them or a pull brought them in. The next sync to the
target writes the record again. So does a `squirrel verify` of a destination
that checks everything and finds every file of the volume fingerprinted.

[`squirrel restore --whole-computer`](/squirrel/guides/disasters/#renew-the-proof-before-you-offload)
removes that time from every record in the index it installs, and so does
`squirrel db restore`, so renew them before you offload.

What a peer reports about its destinations arrives after a sync to it and on
[its own cadence](/squirrel/guides/peer-sync/#what-the-other-machine-holds), shows in
[`squirrel status`](/squirrel/reference/cli/#squirrel-status), and frees
nothing. A target this machine has never synced the volume to refuses every
file, and `status` shows it amber. Sync the volume there from this machine, or
take the name out of `offload_requires`.

`status` judges a required target by the same gate as `offload`, as far as this
machine's records go: its
[`DURABLE`](/squirrel/reference/cli/#squirrel-status) column reads `no` while
those records have `offload` refuse a file of the folder there. Only `offload`
looks at a destination and asks a machine what it still has.

:::caution[A refusal means **not yet**, with one exception]
Every destination can come to prove a file. The exception is an encrypted
destination that holds files which landed without a fingerprint, because its
sftp server
[ran no hash command](/squirrel/guides/verification/#servers-without-a-hash-command):
squirrel only finds that out when it pushes there. A mirror on such a server
only waits for a `verify`, which
[reads its copies back](/squirrel/guides/verification/#a-mirror-on-sftp).

A name that the config declares neither as a destination nor as a node also
loads. `offload` then stops with an error that says so, until you declare the name
or take it out of `offload_requires`.
:::

## The copies of offloaded files are checked

An offloaded file lives on the targets alone, and a copy that rots or disappears there
shows only when something checks it. So, without any setting, the
[agent](/squirrel/guides/agent/) runs
[`squirrel verify`](/squirrel/guides/verification/) every **168 hours** (a week)
on each destination and machine that a folder names in `offload_requires`. And
[`squirrel status`](/squirrel/reference/cli/#squirrel-status) turns amber when a
destination or machine that holds offloaded files of a folder has had no successful
check for **720 hours** (30 days):

```
  usb: holds offloaded files, last successful check 34d ago: run `squirrel verify usb`
```

Two settings change the times, for one destination or in `[agent]` for every
destination:

```toml
[destinations.usb]
type              = "local"
root              = "/media/usb-backup"
format            = "mirror"
verify_every      = "72h"   # time between two checks
verify_warn_after = "336h"  # amber after this long without a successful one
```

A destination's own value wins over the one in `[agent]`, and both win over the
default. A `verify_every` in `[agent]` covers the destinations outside
`offload_requires` too. [`config check`](/squirrel/reference/cli/#squirrel-config-check)
warns when a destination would turn amber sooner than its next check is due.

A machine takes both times from `[agent]` or the defaults. Its check
[asks it for each file offloaded on its word](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file),
and its time counts from the last successful check, or from the first `offload`
that offloaded one it is not recorded to have lost.

A check is successful when the pass succeeded, left nothing `unchecked` and did
more than name losses already cleared or accepted. That doesn't mean every byte
was read. A pass over a
[mirror](/squirrel/guides/verification/#mirrors) compares every copy's size and
modification time. An sftp server with `sha256sum` and `xargs` then hashes every
copy with a fingerprint. Otherwise the pass reads about a tenth of the bytes, on
a local disk and over sftp alike, so damage that keeps size and time can take
about ten checks to show. An encrypted destination is hashed in full, where the
server can hash.

The time counts from the last successful check, or from the folder's first
successful sync to the destination where that is later, so a new destination has
the full time before anything turns amber. The line shows with or without the agent. Without it,
`squirrel verify <destination>` is the check.

`status` turns amber this way only for what `verify` runs on here. **A
destination that only another machine pushes to** is checked there. The weekly
default covers what that machine's own config names in `offload_requires`, so set
`verify_every` there for any other one, such as the offsite behind a hub.

## The durability gate

The gate is evaluated **per file**, against the durability version vectors in
the local index. A file passes for a target only when this machine has synced the
volume there and all three of these hold, for **every** required target:

1. **Coverage** — content with origin `(node, run)` needs the target's recorded
   vector component for that node to be ≥ `run`.
2. **Proof of the bytes** — on a destination, the file's content needs its own
   verified [fingerprint](/squirrel/guides/verification/#fingerprints) there (a
   peer node vouches for what it received instead). A destination that is merely
   holding something of the right size proves nothing.
3. **Freshness** — if [`offload_max_evidence_age`](#evidence-staleness-opt-in)
   is set, the evidence must have been re-verified within it.

On an [encrypted](/squirrel/layouts/encrypted/) destination a file counts only
while the keys it needs are both in `key.txt` and in the last
[kit check](/squirrel/reference/cli/#squirrel-key-check): the first key, which
names the stored file, and the key that opens it. Run `squirrel key check` when
offload asks for it; the age of a check holds nothing back. A lost key costs the
files that need it, and the others are still offloaded.

Files failing the gate are skipped and reported per target — see
[Reading a refusal](#reading-a-refusal).

### Files that arrive while a push runs

The sync to a target also has to be newer than the file. A sync from another
machine can bring files here while this one pushes, and the push may have listed
what to send before they were recorded. So `offload` keeps a file until a sync
to the target has started after the run that recorded the file here had ended,
and succeeded. The next sync sends the file.

### How a component becomes content-verified

A push to an encrypted destination advances its component as `fingerprint-verified` when every object
and pack behind the volume has a verified
[fingerprint](/squirrel/guides/verification/#fingerprints): always on a local
disk, on sftp when the server runs its hash command. While one has none, the
component is recorded as `presence+size`, and offload still frees the files that
have a fingerprint of their own. A fingerprint is recorded only as the file
lands, so a file that landed without one stays without, also after you delete or
offload it here.

A `squirrel verify` that finds an object or pack gone or changed does the same
to every volume with a file in it, until a later pass finds the right bytes
again. See [Reading a pass](/squirrel/guides/verification/#reading-a-pass).

A [mirror](/squirrel/layouts/mirror/) earns it at push time: a `local` disk
flushes every copy and reads it back through BLAKE3, and an sftp server hashes it
with `sha256sum`, before the copy is committed. Once every file of the volume has
such a copy, the push itself advances the component as `fingerprint-verified`.
Where the sftp server gives no hash, the component stays `presence+size` until
`squirrel verify` has read the copies back. A copy a verify pass later finds gone
or changed stops counting for its file until the next push writes it again.

## A required destination is looked at

Right before offload frees files, it opens each required destination and looks
for what this machine's records say is there, about 200 files at a time:

- for a [mirror](/squirrel/layouts/mirror/) copy, a file at the recorded place
  with the recorded size and modification time;
- for an object or a pack on an [encrypted](/squirrel/layouts/packed/) destination, a
  file at its name with the size it has there;
- in both, the folder's `.squirrel-volume`
  [marker](/squirrel/guides/syncing/#first-use-and-the-squirrel-volume-marker) on the destination.

A file is offloaded only when one record that counts is there. So the disk has to be
mounted, or the server reachable. A destination that offload can't look at frees
nothing and is not asked again in that run: the root is missing, a marker is
missing or names another folder, a request fails, or one makes no progress for
ten minutes. An error on a single file, such as a permission, keeps that file.
Ctrl-C ends a look that hangs.

When only a marker is gone, from the right disk or server with the files still on
it, `squirrel sync <folder> --to <destination> --init` writes it again.

**A copy inside the folder is no second copy.** A destination frees nothing when
what it holds lies in the folder itself or below it, for example because its
`root` was moved to the directory above the folder, or leads there through a
symlink.

A local disk compares the directories. An sftp server can show the same disk
again, for example one you also reach as a network share, so while offload looks
there it keeps an empty folder with a random name next to the files and another
at the top of the folder. It asks the server for that name beside each copy and
in every directory above it, up to the top of what the server shows. The files
stay when this machine can't make such a folder, as in a read-only folder or on a
full disk. The destination frees nothing when its server can't be asked about a
directory above the copies, or shows a symlink in the real path of its `root`:
then set `root` to the path the link leads to.

An offload that is killed leaves these empty folders of the batch in hand: one
beside the files of each folder, and one at the top. While no offload of the
folder runs, this removes exactly those, here for a folder at `~/Pictures`:

```sh
find -H ~/Pictures -type d -name '.squirrel-probe-*' -empty -delete
```

**A look finds a missing file, not damage inside one.** It reads no content.
[`squirrel verify`](/squirrel/guides/verification/) is what reads the bytes.

Over sftp there are limits to what a look and a `verify` can tell:

- The server reports times in whole seconds. An older version of the same size,
  from the same second, put back there after the last `verify` passes the look.
  The next `verify` that hashes or reads that copy finds it.
- `verify` tests that the server's commands see the same files as sftp does in
  the folder's own directory there. A directory further down that only sftp
  sees, such as a mount of its own, isn't tested, and an old copy the commands
  find in its place could answer for the real one.
- A server without the `fsync@openssh.com` extension can't be told to write a
  file to its disk. The hash may then come from its memory, and a power loss
  there soon after can take bytes that offload has counted. A later `verify`
  finds that. Encrypted destinations on sftp share this.
- The search for the folder itself sees what the server shows. A server that
  shows only part of a disk hides what lies above that part, and one that answers
  from an old list of a directory can miss the empty folder.

The look only reads: it changes nothing in the index and raises no alarm. The
refusal says what to do, which is usually `squirrel verify <destination>`. On a
mirror the next sync then sends the file again. An encrypted destination refuses that
sync until you have put the missing files back, or started it over with
[`squirrel destination reset`](/squirrel/reference/cli/#squirrel-destination-reset).
Once the files are back, run `squirrel verify` again: until it has read them,
offload keeps the files that rest on them.

`--dry-run` looks in the same way, once for each batch. For a destination on sftp
it makes and removes the empty folders too, which sets the modification date of
the folders around them.

A real run deletes on an answer for one minute after the question. It counts
wall-clock time, which goes on while a laptop sleeps, and treats an answer as old
once the clock is set back. When the hash of a file ends later than that, because
of its size or of the files before it, offload looks and asks again about that
file alone. The age is checked once more right before the file is deleted. A file stays when the
question about it takes more than a minute, or when the answer got old just
before the deletion, as after the process was stopped.

A look asks once about each object, pack or copy that the files in question rest
on. Over sftp each such question takes a round trip for each directory on the way
to the file and one for the file, each directory that holds copies or lies above
them takes one or two more, and each look opens a new connection, so on a slow
link a destination with many objects of their own takes the longest.

## A required node is asked

A peer node is asked in the same place: right before offload frees files that
this machine's records pass for it, it asks the node which of them it still has.
It asks about up to 200 files and 1 GB at a time, a larger file alone, and frees
those before it asks about the next.

The node answers from its index and its disk. It has a file when its index lists
that content at that path, a file of that size is there, and it has just read
that file in full and found that content. So a copy that is damaged under the
same size and time keeps your file, and the refusal says so. A file that the node
has only under another path, or has offloaded itself, counts as gone. The answer
covers the node's own disk and holds for the moment it is given. A node that
doesn't require this machine can start its own offload at any time afterwards,
and free the same file on the proof of its own targets.

The reading takes as long as the files are large, and offload prints nothing
until it is done. It waits ten minutes plus a second for each 10 MB. A file
without an answer by then stays, as do the files that offload would have asked
about after it, and the next offload tries again. The node's answer is used for
one minute, like [a look](#a-required-destination-is-looked-at). Where the
reading took longer, offload asks once more about the files that passed, and the
node goes by size and time for that second answer. Before a file goes later than
a minute after that, the node reads it again.

The node needs files of its own. Where its folder is the one on this machine,
reached over a network share or through a link, it would answer for the very file
that offload is about to delete. So while it asks, offload keeps an empty folder
with a random name next to the files, and asks the node about that name too. A
node that finds it looks at the same folder, and the files stay. A killed offload
leaves these folders too, and
[the same command](#a-required-destination-is-looked-at) removes them.

Offload can't notice it with
[`--dangerously-trust-last-sync`](#trusting-the-last-sync) or with an older
squirrel on the node, and not where a file sync service passes deletions on
between the two machines' folders. A network drive that shows the node an old
list of a folder can hide it too. Keep each machine's folder outside the other's
too: a folder inside the other one isn't always noticed.

While the node has an offload of the volume at work, it confirms no file, so two
machines that require each other keep a copy when both offload at once. A real
run also gets that answer when the node's `endpoint` leads to the asking
machine itself.

A node that can't be reached, or gives no answer, frees nothing. The files of a
folder in which this machine can't make the empty folder stay too, for example
in a read-only folder or on a full disk.

On the node the question only reads. `--dry-run` asks it too, without having it
read any file, so it can list a file that a real run keeps as damaged. It makes
and removes the empty folders like a real run, which sets the modification date of
the folders around them, and writes nothing else on either machine.
[`squirrel status`](/squirrel/reference/cli/#squirrel-status) counts what is
offloadable from this machine's records and the files' age, so offload can free
less than it shows.

## Trusting the last sync

```sh
squirrel offload pictures . --dangerously-trust-last-sync
```

The flag skips the look and the question to the nodes. The records still have to
pass every file through [the gate](#the-durability-gate). **A loss at a target
since the last sync to it then deletes the last copy.** Use it when a target is
away and you accept that risk. The output names every required target that nobody
looked at, with the age of its last sync, before the first file goes. It works
with `--dry-run`, and no setting in the config turns it on.

## Reading a refusal

A refusal is reported **in aggregate**, not once per file: refusals are grouped
by target and cause, with a count each, the act that would clear them, and the
durability-vector coordinates one line below. Every required target is then
listed with how many of the checked files it already covers — so "one target
away" reads differently from "nothing is durable anywhere".

```
$ squirrel offload photos . --dry-run

26 files blocked by the durability gate (of 26 selected):
  cloudbox: 26 files — this machine has never pushed the volume to cloudbox
      itself
      next: sync it there from this machine, or take cloudbox out of
      offload_requires
      coordinates (all 26 files): no successful whole-volume push of this volume
      is on record here
  usbdisk: 1 file — evidence is behind: usbdisk's coverage of content from
      laptop stops short of this file
      next: a whole-volume sync to usbdisk records the evidence here
      coordinates (2020/odd.jpg): component covers origin laptop through run 1,
      this content needs run 3
  (--per-file lists every blocked path with its own reasons)

durability requirements (26 files checked):
  nas       satisfied for 26 of 26
  cloudbox  satisfied for 0 of 26   blocks 26 files
  usbdisk   satisfied for 25 of 26  blocks 1 file
(dry-run) offloaded=0 not_durable=26 drift=0 errors=0
```

Grouping is by (target, cause), so a mixed refusal never collapses: 25 files
blocked on one target and one blocked on another stay two lines, as do two
different causes on the same target. The `coordinates:` line keeps the exact
version-vector numbers reachable — it names the file it came from, and says `all
N files` when every member of the group shares them. `--per-file` additionally
lists every blocked path with its own reasons.

The causes, in the order the gate applies them, then those of
[a destination that is looked at](#a-required-destination-is-looked-at) and of
[a node that is asked](#a-required-node-is-asked):

| Cause | Means |
|---|---|
| **never pushed the volume there** | No successful sync of this volume from this machine to the target is on record. |
| **no durability evidence yet** | Nothing this machine recorded and verified says that the target holds content from that origin node. |
| **evidence is behind** | The target's coverage of that origin stops at an earlier run than this file's. |
| **evidence is too old** | Coverage is sound but was last re-verified outside [`offload_max_evidence_age`](#evidence-staleness-opt-in), or is dated ahead of this machine's clock. |
| **not pushed since this file appeared** | No completed whole-volume sync covers the file: it became present after the last one (re-acquisition), or the run that recorded it [had not ended when that sync started](#files-that-arrive-while-a-push-runs). The next sync covers it. |
| **needs a key that `key.txt` or the last kit check lacks** | An [encrypted](/squirrel/layouts/encrypted/) destination only. The refusal names the key, and the `next:` line says what to do. |
| **not content-verified** | Nothing proves the target holds this file's bytes: no verified fingerprint backs its content, because it landed without one, or a verify pass found its copy, object or pack gone or changed, or could not read it. [When nothing verified proves a file](/squirrel/guides/verification/#when-nothing-verified-proves-a-file) has the repair for each case. |
| **no longer holds this file as this machine recorded it** | The look found the copy, object or pack gone, or with another size or time. The coordinates line names it. |
| **could not show this file** | The look at this one file failed, for example on a permission. The coordinates line says why. |
| **can't look at** | The destination couldn't be looked at: it is not mounted or reachable, a marker is missing or wrong, or it hangs. The coordinates line says which. |
| **is the folder itself or lies inside it** | The destination keeps what it holds inside the folder, so it is no second copy. Give it a `root` outside the folder. |
| **the node no longer has the file** | The node's answer. The coordinates line says what it found, such as `the file is gone from its disk` or `it has other content at this path`. Once the node has indexed, the next sync from this machine puts the file there again, or reports why it can't. |
| **the node is offloading files of this volume** | The node has an offload of the volume open. Run offload again when it has ended. [A required node is asked](#a-required-node-is-asked) lists what else reads like this. |
| **can't be reached** | No connection to the node. |
| **did not finish reading in time** | The node had not read the files after ten minutes plus a second for each 10 MB. Run offload again. If it happens again, look at the node's disk. |
| **gave no answer** | The node answered with an error, which the coordinates line shows. `status 404` means that it runs an older squirrel. |
| **the answers took too long** | What the required targets said about the file was more than a minute old when it was to be deleted: a question about it took that long, the process was stopped or the laptop slept, or the clock was set back. Run offload again. |

## Evidence staleness (opt-in)

`offload_max_evidence_age` is an optional, opt-in defence-in-depth knob: when
set, a target whose durability evidence was last *re-verified* longer ago than
this (in wall-clock time) is treated as stale and refuses the offload, even when
its version-vector coverage is sound. This stops the gate from trusting a
destination that has been dead or unreachable for months on the strength of a
claim never since re-confirmed. A verification time later than this machine's
clock, written while the clock ran ahead, has no age and counts as too old.

A fresh push or a clean verify pass re-stamps the evidence to now and clears the
staleness. A write that carries no verification never refreshes the clock.

The default is **disabled** (no maximum age).

## The unlink is re-checked

Immediately before each unlink, squirrel re-verifies the on-disk bytes against
the indexed row — size, mtime, and BLAKE3, with symlink-refusing traversal — and
skips loudly on any difference: the disk is newer than the index, and unindexed
bytes are never deleted. A [database that a program has
open](/squirrel/guides/peer-sync/#a-database-that-a-program-has-open), or whose
`-wal` or `-journal` file has writes it may lack, stays too, and offload never picks the
files beside a database. The [durability gate](#the-durability-gate) is asked once
more for the file at the same point, so a proof that `squirrel verify` withdraws
while offload runs keeps the file. The look and the question to the nodes are
repeated there, for this file alone, once they are
[more than a minute old](#a-required-destination-is-looked-at), and their age is
checked once more right before the unlink.

Offloaded files flip `present → offloaded` in the index under one `kind='offload'`
run. Each file is recorded first and deleted after that, and a file that stays
gets its record back as it was. Ctrl-C finishes the file in hand and stops before
the next; a file whose look has to be repeated stays. So after Ctrl-C, or when
the process is killed, every file is on disk or recorded `offloaded`, and
[`restore`](/squirrel/guides/restore/) brings the deleted ones back.

The run stays open as long as the offload's process works, and keeps
`index` and `sync` out of the folder. A starting agent leaves it alone,
and [`squirrel runs fail`](/squirrel/reference/cli/#squirrel-runs-fail) refuses
to end it. So to stop an offload that hangs, end its process.
[`destination reset`](/squirrel/reference/cli/#squirrel-destination-reset),
[`db restore`](/squirrel/reference/cli/#squirrel-db-restore) and
[`restore --whole-computer`](/squirrel/reference/cli/#restoring-a-whole-computer) refuse as well until it
ends, with `--force` too, so that no file it deletes drops out of the index.
The last two refuse beside any other command that has the index open.

A killed offload can leave one file on disk that is already recorded
`offloaded`. The next [`index`](/squirrel/guides/indexing/)
[ends the offload's run](/squirrel/concepts/runs/#runs-of-a-killed-process) and
records the file `present`, and after the next sync offload can free it.

A killed offload also makes the next sync or offload of the folder forget which versions
this machine last shared with the others, so that no freed file is deleted elsewhere.
[What that costs](/squirrel/guides/peer-sync/#after-an-older-index-was-installed): delete
again what you had deleted here and not synced.

The indexer treats an offloaded row's on-disk absence as expected (it never
becomes `missing`), and re-acquiring the bytes
([restore](/squirrel/guides/restore/), or copy-back) flips the row back to
`present` at the next index.

:::tip[Preview first]
Run with `--dry-run` to report the durability gate decisions without deleting
anything — add `--per-file` when you want every blocked path listed
individually.
:::
