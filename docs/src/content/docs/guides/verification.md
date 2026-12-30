---
title: Offsite verification
description: squirrel verify re-checks what squirrel stored — packed objects and packs by their fingerprint, a mirror's copies by size, mtime and content — and asks a machine whether it still holds the files offloaded on its word.
---

A copy that was good when it landed can rot, be changed or disappear.
`squirrel verify` checks a destination again, long after the push, and
[asks a machine](#a-machine-lost-an-offloaded-file) whether it still holds your
offloaded files: the ones removed here to free up space because it had them. The
agent also runs it by itself: see
[how the copies of offloaded files are checked](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked).

```sh
squirrel verify archive
squirrel verify
```

With no argument, `verify` covers every [packed](/squirrel/layouts/packed/)
destination, every [mirror](/squirrel/layouts/mirror/) and every machine under
`[nodes]` in config.
[Kopia](/squirrel/layouts/kopia/) destinations check themselves during sync.

## One check of a destination at a time

While you or the [agent](/squirrel/guides/agent/) check a destination, a second
check of it does not start. It says
`another check of this destination is running` and exits non-zero, and it records
no run, raises no alarm and changes nothing in `status`. Run it again once the
first one has ended. The same holds for a machine. On a mirror a pass re-reads only part of the copies, so your
run may not read the ones the first one did. `verify` with no argument still
checks the other destinations, and the agent tries a check it had to skip again
on its next tick.

A check that was killed, stopped with Ctrl-C or ended by a power cut holds nothing
back: the operating system drops its lock, so the next check starts at once. It
can show as `running` in [`squirrel runs`](/squirrel/concepts/runs/) until the
agent next starts or you close it with `squirrel runs fail <id>`. After Ctrl-C the
losses it had found are recorded, alarm included. A check that is
still at work when its run is closed that way vouches for nothing from then on:
it verifies no copy, takes no lost one back and ends no alarm, and it still
records what it finds wrong. The lock is an
empty `….verify-….lock` file next to the index database, one per destination.
Leave these files in place.

## What a pass can tell you

| Destination | A pass checks |
|---|---|
| Packed, `local` | every recorded object and pack, read back in full through BLAKE3 |
| Packed, `sftp` with a hash command | every recorded object and pack, hashed again by the server |
| Packed, `sftp` without one | only that every recorded file is still listed, **not what it holds** |
| Mirror, `local` | every copy's size and mtime, every unverified copy read back, and a tenth of the stored bytes besides |
| Mirror, `sftp` with `sha256sum` and `xargs` | every copy's size and mtime, every copy with a fingerprint hashed again by the server, and [the others read back](#a-mirror-on-sftp) |
| Mirror, `sftp` without them | every copy's size and mtime, every unverified copy downloaded and read back, and a tenth of the stored bytes besides |
| Machine | that it still holds each file offloaded on its word, by its index and the size and mtime on its disk |

## Fingerprints

On a packed destination squirrel records a **fingerprint** for every object and
pack: a hash of the stored file as the destination itself returns it. One per
pack covers all the files inside it.

- **`local`** — the BLAKE3 of the stored bytes, which squirrel reads back, past
  the page cache where the system allows.
- **`sftp`** — the answer of a hash command on the server: `sha256sum` by
  default, or `md5sum`, `sha1sum` or `b3sum` through `hash_algo` (`md5`, `sha1`,
  `sha256`, `blake3`). squirrel tries the command on a known input once per
  session, and at push time compares its answer with the bytes it sent. The
  command line carries only the destination root and the file's hex name, and
  only when both hold nothing but letters, digits, `.`, `_`, `-` and `/`.

On an [encrypted](/squirrel/layouts/encrypted/) destination the fingerprint is
the hash of the encrypted file. While it sends, squirrel also decrypts its own
output and compares it with what went in, so a file that would not open never
gets its name. A later pass compares the encrypted files and decrypts nothing.
It also checks that `key.txt` holds the keys each file needs: a
[lacking key](#reading-a-pass) is a finding.

```toml
[destinations.archive]
# ...
hash_algo    = "sha256"  # packed sftp only
verify_every = "168h"    # the agent runs verify on this cadence
```

## Servers without a hash command

Some SFTP servers take files and run nothing. A root path with other characters
than those above has the same effect. A packed push to such a server succeeds
with a warning, and every fingerprint stays **pending**:

- the durability evidence is recorded as `presence+size`, and
  [offload](/squirrel/guides/offloading/) never frees a file that has no
  fingerprint;
- `verify` counts the files as `pending`, and notices only the ones that are
  gone. `status` still takes such a pass as a successful check, though it read
  nothing;
- a lost object or pack that returns there stays lost, since no pass can confirm
  it, and `squirrel verify clear-alarm <destination>` ends the alarm;
- [`squirrel restore`](/squirrel/guides/restore/) still checks every file it
  brings back against its BLAKE3.

A [mirror](#a-mirror-on-sftp) on such a server proves its files all the same:
`verify` downloads them and reads them back. The rest of this section is about
packed destinations.

A fingerprint is recorded only as a file lands, where the server's hash is
compared with what was sent. A file that landed without one stays `pending` for
good, and the evidence of a volume that holds such a file, or held it once, stays
`presence+size`, also after you delete or offload it. This machine still offloads
the files that have their own fingerprint.

:::caution[Set up the hash command before the first push]
A sync alone never sends those files again. If the server gets a hash command
later, have them sent again to the same `root` as in
[Repairing a lost object or pack](#repairing-a-lost-object-or-pack), with nothing
to move away.

The sync uploads every file that is on this machine and checks it. Where the
name already holds those bytes, the file there stays and the second copy remains
under `<volume>/.squirrel-staging/`, so the server needs that much room. An
offloaded file you did not restore stays without a fingerprint.

An encrypted destination sends nothing where a file is already at the name.
squirrel downloads that file instead and takes it only if it decrypts to the
expected content, so such a file costs a download and leaves no second copy.
:::

## Reading a pass

Per recorded object or pack:

- a **match** stamps it verified in the index;
- one that **landed without a fingerprint** stays `pending`: verify checks only
  that it is there;
- one an sftp server **cannot hash this pass** — its hash command is gone, or the
  file was fingerprinted under another `hash_algo` — is counted as `unchecked`:
  neither re-confirmed nor a finding;
- a **mismatch or missing file** prints one loud line and exits non-zero — that
  is potential corruption or tampering.

An object or pack found gone or changed stays **lost** until a `verify` confirms
it by its fingerprint. Until then every pass that finds a file it can't check
against the fingerprint reports it, as `recorded as lost, and this pass could not
confirm that it is back`. Once you
[cleared the alarm](#clearing-the-alarm-of-a-lost-object-or-pack) of the loss, a
pass names it and counts it as `still_lost`, not as a finding.

For such a finding squirrel leaves the destination as it is and keeps the
recorded fingerprint, for inspection and for the next comparison. The object or
pack loses its verified mark, and every volume with a file in it drops to
`presence+size`: [offload](/squirrel/guides/offloading/) refuses the files in
that object or pack. A peer's `status` learns of it at its next durability pull.
Clearing the alarm changes none of this.

A **lacking key** is a finding too, on an
[encrypted](/squirrel/layouts/encrypted/) destination: a recorded file needs a
key that `key.txt` doesn't hold. The pass counts such files from its records
before it opens the root, so it says so also when the root doesn't open without
that key. It counts them as `lacking_key`, names the key, raises the alarm and
exits non-zero, and withdraws no verified mark for them. Copy the key into
`key.txt` from a kit that holds it and run
`squirrel verify <destination>` again. If no kit holds it, declare a new
destination under a new name with a new, empty root, sync to it with `--init`,
and restore offloaded files before you remove the old one. `verify clear-alarm`
ends this alarm too, and the next `verify` raises it again until the key is back.

A pass that cannot check a file (`unchecked`) withdraws nothing for it. A file
it fails to read loses its verified mark, without an alarm, and every volume with
a file in it drops to `presence+size`, until a pass reads the right bytes again.
It doesn't stop the pass: the pass checks all the others, records what is missing
or changed, then fails and renews no evidence. It stops at once, changing nothing
more, when a volume's marker can't be read any more: the disk or the server is
gone.

A pass also counts a file as `unchecked`, on any destination, when its record
changed while the pass ran, for example because a refused sync took away its
verified mark. The file is left to a later pass.

A pass first reads each volume's `.squirrel-volume` marker and stops, checking
nothing, when one is missing: an unmounted disk must not read as every copy
gone. A volume whose copies on a mirror are all recorded as lost may have left
it, folder and all: a pass without such a volume's marker leaves it out and
checks the rest. On a mirror that holds no copy at all, the pass stops when none
of these volumes has its marker. Each pass is recorded as an `audit` run, with
the destination and counters in the run's audit trail.

A mirror that holds no copy at all is the exception. There is nothing to check,
so a pass that finds none of the lost copies back, and has no loss left to
report, counts as no check and says how many are recorded as lost. Its look for
them is a run in [`squirrel runs`](/squirrel/concepts/runs/), so
[`squirrel runs fail`](/squirrel/reference/cli/#squirrel-runs-fail) can end one
that hangs. `status` stays
amber from the pass that found the loss, until a copy is back, written by a sync
or put there, and a `verify` has passed over it, or until every loss there is
accepted and none of the lost content is in a file here.

## When nothing verified proves a file

[`offload`](/squirrel/guides/offloading/) frees a file only while something
verified proves it on each required destination. Otherwise it refuses the file as
**not content-verified**. `squirrel verify <destination>` shows which case you
have. A file that needs a key which `key.txt` or the last
[kit check](/squirrel/reference/cli/#squirrel-key-check) lacks is refused for
that instead, and the refusal names the key.

### An object or pack is gone, changed or unreadable

See [Repairing a lost object or pack](#repairing-a-lost-object-or-pack).

### A sync refused a destination

A push refuses when the destination no longer shows the last successful sync: a
[mirror](/squirrel/layouts/mirror/)'s receipt or a
[packed](/squirrel/layouts/packed/) destination's placement map is not there, for
example because an older copy of the root is in its place, or the layout was
switched. The root may lack files of any volume, so the refusal takes the
verified mark off every copy recorded on the destination, in every volume, and
[offload](/squirrel/guides/offloading/) frees nothing on their strength. On a
mirror it records no copy as lost and raises no alarm. A `--dry-run` refuses too
and changes nothing, so the records stay until a sync has refused. Until then
offload counts them for every file that it still
[finds there](/squirrel/guides/offloading/#a-required-destination-is-looked-at).

Put the right root and layout back and run `squirrel verify <destination>` once.
A pass checks every copy without a verified mark, so on a `local` disk, and on
an sftp mirror whose server gives no hash, that one reads everything the
destination holds. On a packed sftp destination, a server that can't compute the
recorded hash, because it lost the command or `hash_algo` changed since the
upload, confirms nothing: restore the command or set `hash_algo` back, then run
`verify` again.

On a mirror, a `verify` that ran while the wrong root was in place has recorded
the copies missing there as lost. With the right root back, `verify`
[finds them again](#a-lost-mirror-copy-that-is-back).

### A mirror copy is gone or changed

If the copy [is back where it was](#a-lost-mirror-copy-that-is-back), one
`squirrel verify <destination>` is enough. Otherwise the next sync writes it
again if the file is unchanged here and its volume still syncs there. A sync
that finds the loss itself can
[raise the alarm](#a-mismatch-latches-an-alarm) too. Once every lost copy is
back, a pass clears the alarm:

```sh
squirrel sync <volume> --to <destination>
squirrel verify <destination>
```

For an [offloaded](/squirrel/guides/offloading/) file, first bring it back from
a destination or a machine that holds it, then run the two commands above. The
mirror itself does when it has the same content at another path or in its
history. Index the volume first, so that the restore doesn't replace a file
edited since the last index:

```sh
squirrel index <volume>
squirrel restore <volume> --from <name> --in-place
squirrel index <volume>
```

Some copies don't come back this way: the file is lost, you changed or deleted
it here since, its volume no longer syncs there, or the copy was an old version
in `.squirrel-history`. Once every other copy is back, note which they were and
run `squirrel verify clear-alarm <destination>`. It ends the alarm for all of them, and
later passes go on looking for them. Where all of them are offloaded files that
you give up, their [tombstones](/squirrel/reference/cli/#squirrel-tombstone) end
the alarm, and you need no `verify clear-alarm`.

It covers only what a finished `verify` has reported. Where a sync, or a
`verify` that was stopped, found a loss that no pass has named yet, the command
changes nothing and says so. Run `squirrel verify <destination>`, which lists
those copies as missing, then `squirrel verify clear-alarm <destination>` again.
It prints each copy it covers that no earlier `verify clear-alarm` did.

Both commands write `an earlier version of <path>` for a lost copy whose path a
later version took: the file you find there is the newer one.

### A lost mirror copy that is back

A disk that was swapped for another or for an older copy of itself can hold the
right files again later. So each pass also looks for the copies recorded as lost,
where they were, and counts one again when it is there with its recorded size and
mtime and a read of it gives the recorded content. On sftp that downloads the
copy. Size and time alone never count one again, since the read that lost it may
have found damage that they don't show.

The pass then prints how many copies are back, checks them from then on like any
other copy, and ends the alarm once nothing else is lost. A copy that is still
lost prints nothing and raises no alarm, once a finished pass has reported it.
Until then the pass lists it as missing and raises the alarm, unless the mirror
holds its content at another path or in its history.

A sync can come first: a new file took the path on this machine, and the lost
copy is where it was again. The sync reads that copy, and when its content
matches the record it moves it into `.squirrel-history` as the
version it is. The next pass counts it there. Other bytes move into
`.squirrel-history` with a warning, and the loss stays.

A copy stays lost while a newer one holds its place, and while a sync of its
volume to that destination is at work: the next pass takes it. A sync holds a
lock for as long as its process works, so a killed one holds nothing back, and a
run ended with [`squirrel runs fail`](/squirrel/reference/cli/#squirrel-runs-fail)
or by the agent's start doesn't count as a stopped sync. The lock is an empty
`….sync-….lock` file next to the index database, one per volume and destination.
Leave these files in place.

### A mirror copy can't be read

`verify` fails and names the first file it could not read. Every pass checks
each copy that has no verified mark, so once the copy is readable again, one
`squirrel verify <destination>` brings the mark back.

If it stays unreadable and the file is on this machine, move the copy out of the
volume's directory on the destination, keep it, and run:

```sh
squirrel verify <destination>              # records the copy as gone
squirrel sync <volume> --to <destination>  # writes it again
squirrel verify <destination>              # clears the alarm
```

**Don't move, delete or overwrite the copy of an offloaded file**: it may be the
last one. `squirrel query <path>` shows whether a file is `offloaded`. If another
destination holds it, bring it back from there as above, and then take the steps
for a file that is on this machine. If none does, remove what stops the read
(a permission, a cable, the disk's connection), or copy what the disk still
returns to a place outside the volume, and leave the original where it is.

### The index was recovered or restored

[`squirrel recover`](/squirrel/guides/recovery/#renew-the-proof-before-you-offload)
and `squirrel db restore` stop the index they install counting what it records
about any target, and [`status`](/squirrel/reference/cli/#squirrel-status) reads
each destination with a copy on record as `unverified` until a `verify` of it
has finished. Run `squirrel verify <destination>` and then
`squirrel sync --to <destination>`. If `verify` finds something, run it again
after the sync. For a machine under `[nodes]`, run `squirrel sync --to <name>`.
Both commands also undo every `verify clear-alarm`, and every alarm that a
tombstone ended, of a
[lost object or pack](#clearing-the-alarm-of-a-lost-object-or-pack), of a lost
mirror copy and of a
[offloaded file a machine lost](#a-machine-lost-an-offloaded-file), and set aside what
earlier checks reported lost: a copy still gone raises the alarm again, and
`squirrel verify clear-alarm <destination>` ends it once a `verify` has named the
copy again.

### A file on a server without a hash command

See [Servers without a hash command](#servers-without-a-hash-command).

### A kopia repository

The refusal names the evidence `kopia-verify`, and a
[kopia repository proves no file](/squirrel/layouts/kopia/#what-it-proves). Take
its name out of `offload_requires`. If the name now belongs to a destination of
another type, the old kopia record can stay in the way: add a destination with a
new name and an empty root to `sync_to`, sync each volume there with `--init`,
and put the new name in `offload_requires`.

## Repairing a lost object or pack

Nothing sends it again by itself, because the index still records it. While an
object or pack that a volume's present files need is missing or cut short, a push
of that volume is refused. Where the bytes are lost for good and no file on this
machine needs them, there is nothing to repair:
[clear the alarm](#clearing-the-alarm-of-a-lost-object-or-pack). Otherwise two ways
lead back:

- **Put the right bytes back**, from a snapshot of the disk or the server, say,
  and run `squirrel verify <destination>`. The pass restores the verified mark
  and the volume's evidence, and a clean one clears the
  [alarm](#a-mismatch-latches-an-alarm). This keeps every record. A file that
  only could not be read needs no more than that pass, once it reads. For an
  object whose file is still on this machine, a copy is enough: the object's name
  is the file's BLAKE3, so `squirrel query <name>` shows the path, and you copy
  that file to `objects/<name>` under the destination root.
- **Send it again** from this machine:
  1. **Restore the offloaded files first.** Run `squirrel index <volume>`, so
     that the restore doesn't replace a file edited since the last index. Then
     `squirrel restore <volume> --from <destination> --in-place` brings back
     what still reads and names each file it can't, and another
     `squirrel index <volume>` records them as present, so the next sync sends
     them.
  2. **Move a changed or unreadable object or pack away**, out of the
     destination root, and keep it: a damaged pack may hold a file the restore
     could not bring back. A push never replaces a file, so it fails by name on
     such a one that it would write again. A missing one needs no such step.
  3. `squirrel destination reset <destination> --yes`, then
     `squirrel sync <volume> --to <destination>` for every volume that uses it.
     When the reset refuses for offloaded files that step 1 could not restore,
     add `--forget-offloaded`, which gives them up.
  4. `squirrel verify <destination>` checks everything it holds now. Then
     `squirrel verify clear-alarm <destination>` ends the alarm, if one stands: a pass
     can't do that after a reset.

The reset forgets what the index records as uploaded there, and the sync sends
only files that are on this machine. An offloaded file you did not restore stays
on the destination and `restore` still finds it, but `verify` no longer checks
it.

## A pass keeps evidence current

The push itself records the durability evidence that
[`offload`](/squirrel/guides/offloading/) uses. A clean pass confirms it again,
which counts for
[evidence staleness](/squirrel/guides/offloading/#evidence-staleness-opt-in). A
pass that counted a file as `unchecked` confirms nothing again, so the evidence
keeps ageing.

## A mismatch latches an alarm

A mismatch does not just print and exit non-zero — it raises a **standing alarm**
on the destination that outlives the run. The alarm shows on the TUI dashboard
and in [`squirrel status`](/squirrel/reference/cli/#squirrel-status) until it is
dealt with, so a corruption finding cannot scroll away in the runs list while
later syncs push on as if nothing happened. A
[offloaded file that a machine lost](#a-machine-lost-an-offloaded-file) raises one on the
machine.

A sync of a [mirror](#mirrors) raises it too. It looks at the paths it writes or
confirms, and at what stands in their way, and a recorded copy it finds gone or
changed there stops counting for its file. It raises the alarm when the volume
holds that content in no file here. Otherwise it warns and writes the copy again,
so in an emptied mirror folder it raises no alarm for files that are on this
machine. It does for the old version of a file that was edited since its last
sync, because that version is then nowhere. A sync doesn't look at files that
are unchanged since the last one: `verify` finds those gone and raises the
alarm, and the next sync writes them again.

If a sync finds a loss while the file is still here, but fails before it writes
the copy again, there is no alarm yet. Should you then delete or change the file,
the alarm comes with the first sync after an
[`index`](/squirrel/guides/indexing/) that records it. A `verify clear-alarm` covers
every loss a finished `verify` has reported, of a file that an `offload` had
offloaded, or an `index` had recorded gone or changed, by then, and no later sync
raises it again. A loss it covered comes back once if you had deleted the
file and a new one takes its path, if the file was restored and offloaded again
before a sync wrote it to the mirror, or if its `offload` was killed and the run
was closed only after the `verify clear-alarm`.

A sync of a [packed](/squirrel/layouts/packed/) destination raises it when the
root lacks an object or pack the index records there, also while a file here
still holds the content, because no sync sends a recorded object or pack again.
It does so after [`recover` or `db restore`](#the-index-was-recovered-or-restored)
too. It names one affected file, also when it refuses the push. Deleting that
file and syncing again leaves the alarm standing. A loss whose
[alarm you cleared](#clearing-the-alarm-of-a-lost-object-or-pack) raises it no
more.

Clear it either way:

```sh
squirrel verify archive              # a clean pass clears the alarm itself
squirrel verify clear-alarm archive  # or end it yourself
```

A clean pass leaves the alarm standing, and says why, when:

- it counted files as `unchecked`;
- an object or pack recorded there has lost its verified mark or was found
  gone, and neither `verify clear-alarm` nor a tombstone covered that loss, for
  example because a sync found it gone after the pass had checked it. The next
  `verify` checks it again;
- [`squirrel destination reset`](/squirrel/guides/recovery/#resetting-a-wrecked-destination)
  has since forgotten what was found;
- a mirror lost a copy that no sync has written again and no pass has
  [found back](#a-lost-mirror-copy-that-is-back), unless it holds the content
  elsewhere.

`verify clear-alarm` ends the alarm, and
[`status`](/squirrel/reference/cli/#squirrel-status) stays amber while a failed
`verify` still stands, and none does where
[nothing is left to check](/squirrel/reference/cli/#squirrel-status). An offloaded file that is lost everywhere keeps the folder
amber until you accept that with
[`squirrel tombstone`](/squirrel/reference/cli/#squirrel-tombstone), which
also ends an alarm that is about nothing but files you have accepted this way.
The record of a lost copy stays after either, so a clean pass leaves a later
alarm on the same mirror standing too, unless a sync has written that copy again
or a pass has found it back.

The raise and the clear are both recorded, with the operator's name on a
`verify clear-alarm` or a tombstone — "someone decided this was fine" stays as
auditable as the failure that raised it.

### Clearing the alarm of a lost object or pack

On a packed destination `squirrel verify clear-alarm <destination>` also records
every lost object and pack it covers, and prints one line for each. From then on:

- each `verify` still names them, as `still lost, and its alarm was cleared
  earlier`, and does not fail because of them;
- they raise no alarm again, and they never count for
  [`offload`](/squirrel/guides/offloading/);
- a copy that a `verify` confirms by its fingerprint counts again, and losing it
  once more raises the alarm.

An alarm that a [tombstone](/squirrel/reference/cli/#squirrel-tombstone) ends is
recorded the same way.

It covers only what a finished `verify` has reported. Where the destination
lost more since then, for example because a sync found a loss after you read the
output, it changes nothing and says so. Run `squirrel verify <destination>`,
read what it names, then `squirrel verify clear-alarm <destination>` again.

While every object and pack recorded on the destination is a loss whose alarm was
cleared, a `verify` passes but confirms nothing: it counts as no check and ends no
failed one. `status` drops the failed `verify` all the same, since nothing is left
there to check. Where one of the lost files is still on this machine it stays
amber until a pass confirms something there again: a copy that is back, or one
that a sync has written since. An offloaded file that is lost everywhere keeps
its folder amber until it has a tombstone.

A volume that holds a lost content, or held it once, keeps its evidence on that
destination at `presence+size`, and its syncs go on saying how many contents have
no fingerprint. This machine still offloads the files that have their own.
Clearing the alarm repairs nothing: while a file on this machine has no
copy there but the lost one, a sync of its volume still refuses, and
[Repairing a lost object or pack](#repairing-a-lost-object-or-pack) has the way
out.

## Mirrors

A [mirror](/squirrel/layouts/mirror/) records every copy it stored, and verify
checks those, the live ones and those in `.squirrel-history`, and looks for the
ones [recorded as lost](#a-lost-mirror-copy-that-is-back):

- by size and mtime, one `lstat` each;
- on sftp, by the hash [the server computes](#a-mirror-on-sftp) over every copy
  with a fingerprint;
- on a `local` disk, and on sftp for the copies the server gives no hash for, by
  re-reading through BLAKE3 every copy without a verified mark, and besides
  those the least recently checked copies until it has read a tenth of their
  bytes, so every byte is read again within about ten passes.

The pass prints `hashed=` for the copies the server's hash confirmed and
`reread=` for those it read.

A copy found gone or changed prints one loud line, latches the
[alarm](#a-mismatch-latches-an-alarm), and stops counting as evidence for its
file, and the volume's evidence drops to `presence+size` until the next push
writes the lost copy again. That push writes
it again as long as the index still holds that file there, with a warning; the
copy that was found keeps its place in history if the push has to move it aside.
Before a pass records a copy as gone, it reads the volume's marker again: when
that is gone too, the pass ends there and records nothing more.

A mirror earns its fingerprints at push time, before a copy is committed: a
`local` disk flushes it and reads it back through BLAKE3, and an sftp server
hashes it with `sha256sum`. A pass earns the fingerprint of any copy it reads
that has none.

### A mirror on SFTP

A push computes the SHA-256 of the bytes it sends and records it as the copy's
fingerprint when the server's `sha256sum` of the staged file agrees. It asks
about a batch of staged files in one command. A file the command gives another
hash for is downloaded before it gets its name, and only that read fails it,
with the version there left in place. A file the command gives no answer for is
asked about on its own, and another hash fails it then. A server that takes a
hash command and answers nothing for ten minutes is asked for no further hash in
that push: the files land without a fingerprint, and the push warns. A pass has
the server hash every copy that has a fingerprint again:

- It runs one fixed command, `xargs -0 sha256sum`, and sends the file names on
  its input, so no shell reads them. A name with a backslash or a line break is
  never sent: that copy is read back.
- An answer can only confirm. A copy for which the server gives another hash is
  downloaded in the same pass, and only that read records it as lost.
- A copy without an answer is downloaded and read back, on the rotation above.
  That is so where the server lacks `xargs` or `sha256sum`, or runs no commands,
  and for whatever a failed or cut-off command did not answer.
- Before it trusts an answer, a pass writes a few random bytes to
  `<volume>/.squirrel-staging/`, has the server hash them and removes them. A
  server whose commands see other folders than SFTP does, for example behind a
  `chroot` for SFTP alone, fails that test, and its copies are read back.

A read computes BLAKE3 and SHA-256 together, so a copy without a fingerprint —
written by an older squirrel, or by a push to a server that gave no hash — is
proven without a new upload.

:::note[The first pass may download everything]
A copy without a fingerprint is read by the next pass, so the first `verify` of
a mirror an older squirrel wrote downloads all of it, once. The agent's
`verify_every` does the same by itself.
:::

The server's hash may come from its memory rather than its disk. And a server
that answers `sha256sum` from hashes it stored at upload would confirm a damaged
file. squirrel can tell neither apart.

## A machine lost an offloaded file

[`offload`](/squirrel/guides/offloading/) may have offloaded a file here because a
machine under `[nodes]` in `offload_requires` had it. `squirrel verify <machine>`
asks that machine about every such file, and the
[agent](/squirrel/guides/agent/) does it once a week, or as `[agent]
verify_every` says, while a folder names the machine in `offload_requires`. A
file that only destinations were required for is not asked about.

The machine holds a file when its index lists it and it is on the disk there with
the recorded size and mtime, at its path or moved to another one of the folder.
The content is not read, so damage that keeps size and mtime shows once a
[deep audit](/squirrel/guides/auditing/) on that machine has found it. Where
another machine edits an offloaded file, or a file and a folder take each other's
place, the machine moves the old version under `.squirrel-history/`, or as a
conflict under `.squirrel-conflicts/`, and still holds it there. Where that move
was interrupted, or the disk there ignores case and the new name differs in case
only, the pass can call the file lost until `squirrel index <volume>` has run
there.

A file it no longer holds is printed with the reason, also one that the machine
offloaded itself. The pass exits non-zero and raises the
[alarm](#a-mismatch-latches-an-alarm), and `status` names a lost file. A pass
that can't reach the machine, finds it offloading files, or finds the folder there
without its `.squirrel-volume` marker, fails and raises and ends no alarm. On a
machine that only receives and never ran an index, the folder has no marker yet,
so an unmounted disk there looks like lost files; `squirrel index <volume>`
there once ends that.

To put the file on the machine again, first run `squirrel index <volume>` there:
while its index still lists the file, a sync sends nothing. Then bring the file
back here from a destination that holds it, index and sync:

```sh
squirrel index <volume>
squirrel restore <volume> <path> --from <destination> --in-place
squirrel index <volume>
squirrel sync <volume> --to <machine>
squirrel verify <machine>
```

Offload the file again afterwards. A damaged file comes back as a
[conflict](/squirrel/guides/peer-sync/#conflicts-and-the-contested-freeze): the
machine keeps the damaged bytes under `.squirrel-conflicts/`, and
`squirrel conflicts resolve <volume> <path>` ends it.

A laptop behind a hub often has no destination of its own. Bring the file back on
the hub, then run `squirrel verify <machine>` on the laptop:

```sh
squirrel restore <volume> <path> --from <destination> --in-place
squirrel index <volume>
```

To leave it lost, run `squirrel verify clear-alarm <machine>`. It ends the alarm for exactly the
files that a finished pass has reported, and later passes name them without
failing. A file that is here or on the machine again starts over: losing it
raises the alarm again. For offloaded files that are gone for good, their
[tombstones](/squirrel/reference/cli/#squirrel-tombstone) end the alarm too, also
where the machine holds no file any more. A pass that then finds none of them
counts as no check.

`status` doesn't see that the machine lost a file which is still on this one:
`offload` asks about it and keeps it.
