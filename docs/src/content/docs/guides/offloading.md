---
title: Offloading
description: Delete local bytes only after proving the content is durable on every required target. The only squirrel command that deletes user data — never a blind delete.
---

`squirrel offload` deletes the **local** copy of files whose content is provably
stored on every target the volume's offload policy requires — never a blind
delete. It is the **only** squirrel command that deletes user data.

```sh
squirrel offload pictures 2019/             # a subtree
squirrel offload pictures --older-than 90d  # by age (indexed mtime)
squirrel offload pictures . --dry-run       # report the gate decisions, touch nothing
```

Selectors are volume-relative paths/prefixes plus `--older-than` (combinable);
selecting the whole volume takes an explicit `.`. At least one selector is
required.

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
destination/node namespace that `sync_to` uses; they may also name targets only a
*peer* pushes to (evidence arrives through the
[peer durability pull](/squirrel/guides/peer-sync/)), and a name whose evidence
has not arrived yet simply keeps the gate closed.

:::caution[An unsatisfiable requirement is a config error, not a closed gate]
A target that can *never* produce evidence the gate accepts is rejected when the
config loads, rather than leaving a gate that silently never opens. That is every
[mirror](/squirrel/layouts/mirror/) on `sftp`, which reads nothing back and never
hashes your file names on the server, so its copies are never fingerprinted. It
is also every [kopia destination](/squirrel/layouts/kopia/). To get the config
loading again, take the name out of `offload_requires`, or name a destination
that can prove files: a mirror on a `local` disk, a
[packed](/squirrel/layouts/packed/) destination or a peer node. The check covers
targets only a peer pushes to as well, using the capabilities that peer reports.

A refusal you see therefore means **not yet**. The one exception is a packed
destination holding files that landed without a fingerprint, because its sftp
server [ran no hash command](/squirrel/guides/verification/#servers-without-a-hash-command):
squirrel only finds that out when it pushes there.
:::

## Kopia destinations

A [kopia destination](/squirrel/layouts/kopia/) belongs in `sync_to`: it never
frees your disk, and over time it loses every file that is gone from the disk,
offloaded ones included. [What it proves](/squirrel/layouts/kopia/#what-it-proves)
says why.

## The durability gate

The gate is evaluated **per file, entirely offline**, against the durability
version vectors in the local index. A file passes for a target only when all
three of these hold, for **every** required target:

1. **Coverage** — content with origin `(node, run)` needs the target's recorded
   vector component for that node to be ≥ `run`.
2. **Proof of the bytes** — for a destination this machine pushes to, the file's
   content needs its own verified
   [fingerprint](/squirrel/guides/verification/#fingerprints) there (a peer node
   vouches for what it received instead). A destination that is merely holding
   something of the right size proves nothing. Evidence pulled from a peer is
   taken for the component as a whole, because the fingerprints behind it are on
   the peer.
3. **Freshness** — if [`offload_max_evidence_age`](#evidence-staleness-opt-in)
   is set, the evidence must have been re-verified within it.

On an [encrypted](/squirrel/layouts/encrypted/) destination a file counts only
while the keys it needs are both in `key.txt` and in the last
[kit check](/squirrel/reference/cli/#squirrel-key-check): the first key, which
names the stored file, and the key that opens it. Run `squirrel key check` when
offload asks for it; the age of a check holds nothing back. A lost key costs the
files that need it, and the others are still freed. Evidence that another machine
reported never counts for a destination that this machine's config declares
encrypted.

Files failing the gate are skipped and reported per target — see
[Reading a refusal](#reading-a-refusal).

### How a component becomes content-verified

A packed push advances its component as `fingerprint-verified` when every object
and pack behind the volume has a verified
[fingerprint](/squirrel/guides/verification/#fingerprints): always on a local
disk, on sftp when the server runs its hash command. While one has none, the
component is recorded as `presence+size`: this machine still offloads the files
that have a fingerprint of their own, and a peer, which can't check single files,
offloads none on this machine's evidence. A fingerprint is recorded only as the
file lands, so a file that landed without one stays without, also after you
delete or offload it here. Evidence a hub relays can open an edge machine's gate,
as long as the hub has a `verify_every` cadence for that destination.

A `squirrel verify` that finds an object or pack gone or changed does the same
to every volume with a file in it, until a later pass finds the right bytes
again. See [Reading a pass](/squirrel/guides/verification/#reading-a-pass).

A mirror on a `local` disk earns it at push time: every copy is flushed to the
disk, then read back through BLAKE3 before it is committed, so once every file of
the volume has such a copy, the push itself advances the component as
`fingerprint-verified`. A copy a verify pass later finds gone or changed stops
counting for its file until the next push writes it again.

:::note[One file without a fingerprint stops the peers]
A peer takes evidence for a volume as a whole. One file without a fingerprint, or
one lost object or pack, therefore stops peers from offloading any file of that
volume on this machine's evidence. This machine refuses only the files concerned.
:::

## Reading a refusal

A refusal is reported **in aggregate**, not once per file: refusals are grouped
by target and cause, with a count each, the act that would clear them, and the
durability-vector coordinates one line below. Every required target is then
listed with how many of the checked files it already covers — so "one target
away" reads differently from "nothing is durable anywhere".

```
$ squirrel offload photos . --dry-run

26 files blocked by the durability gate (of 26 selected):
  cloudbox: 26 files — no durability evidence yet: cloudbox has never reported
      holding content that originated on laptop
      next: no completed push to cloudbox is recorded on this node, so a
      whole-volume sync must happen where cloudbox is reachable — here, or on
      the peer that pushes there, whose evidence arrives with the next
      durability pull
      coordinates (e.g. 2019/p1.jpg): durability vector has no component for
      origin laptop; it must cover origin run 1
  usbdisk: 1 file — evidence is behind: usbdisk's coverage of content from
      laptop stops short of this file
      next: a whole-volume sync to usbdisk records the evidence here
      coordinates (2020/odd.jpg): component covers origin laptop through run 1,
      this content needs run 3 (locally verified)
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

The causes, in the order the gate applies them:

| Cause | Means |
|---|---|
| **no durability evidence yet** | The target has never reported holding content from that origin node — nothing recorded at all. |
| **evidence is behind** | The target's coverage of that origin stops at an earlier run than this file's. |
| **evidence is too old** | Coverage is sound but was last re-verified outside [`offload_max_evidence_age`](#evidence-staleness-opt-in). |
| **not pushed since this file appeared** | No completed whole-volume sync covers the run in which the path became present (re-acquisition). |
| **needs a key that `key.txt` or the last kit check lacks** | An [encrypted](/squirrel/layouts/encrypted/) destination only. The refusal names the key, and the `next:` line says what to do. |
| **not content-verified** | Nothing proves the target holds this file's bytes: no verified fingerprint backs its content, because it landed without one, or a verify pass found its copy, object or pack gone or changed, or could not read it. [When nothing verified proves a file](/squirrel/guides/verification/#when-nothing-verified-proves-a-file) has the repair for each case. |

## Evidence staleness (opt-in)

`offload_max_evidence_age` is an optional, opt-in defence-in-depth knob: when
set, a target whose durability evidence was last *re-verified* longer ago than
this (in wall-clock time) is treated as stale and refuses the offload, even when
its version-vector coverage is sound. This stops the gate from trusting a
destination that has been dead or unreachable for months on the strength of a
claim never since re-confirmed.

It is **fail-closed**: evidence with an unknown verification time (a row migrated
from before the column existed, or one only ever touched without re-verification)
is refused too.

- A local re-verification (a fresh push) re-stamps the evidence to now and clears
  the staleness.
- A durability pull re-stamps only to the *responding peer's own* last
  verification instant, relayed over the wire and capped at now — so a
  destination gone dead behind a peer that keeps answering ages out here too, and
  the pull cannot make evidence look fresher than the peer actually holds it.

The default is **disabled** (no maximum age), so existing configs are unaffected.
Only an equal-value re-confirmation that carries no verification never refreshes
the clock, so the age tracks genuine checks rather than no-op touches.

## The unlink is re-checked

Immediately before each unlink, squirrel re-verifies the on-disk bytes against
the indexed row — size, mtime, and BLAKE3, with symlink-refusing traversal — and
skips loudly on any difference: the disk is newer than the index, and unindexed
bytes are never deleted.

Offloaded files flip `present → offloaded` in the index under one `kind='offload'`
run. The indexer treats an offloaded row's on-disk absence as expected (it never
becomes `missing`), and re-acquiring the bytes
([restore](/squirrel/guides/restore/), or copy-back) flips the row back to
`present` at the next index.

:::tip[Preview first]
Run with `--dry-run` to report the durability gate decisions without deleting
anything — add `--per-file` when you want every blocked path listed
individually.
:::
