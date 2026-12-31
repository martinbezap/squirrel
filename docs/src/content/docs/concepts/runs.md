---
title: Runs & the audit trail
description: Every index, sync, verify, and offload is recorded as a run. Runs are an audit trail, never auto-pruned — any retention is explicit and operator-driven.
---

Every operation squirrel performs is recorded as a **run** in the `runs` table:
[index](/squirrel/guides/indexing/), [sync](/squirrel/guides/syncing/),
[verify](/squirrel/guides/verification/), and
[offload](/squirrel/guides/offloading/) each write a run row.

## Runs are never auto-pruned

The `runs` table follows the same no-loss spirit as the
[content model](/squirrel/concepts/content-model/), by **policy** rather than
schema: squirrel never auto-prunes runs. They are an audit trail, and any
retention is explicit and operator-driven only.

This means the run history grows over time — that is intentional. It is the
record of what squirrel did to your data, and it is the evidence behind the
[offload durability gate](/squirrel/guides/offloading/): content with origin
`(node, run)` is only offloaded, that is removed here to free up space, once a
target's recorded durability vector covers that run.

## Listing runs

```sh
squirrel runs
squirrel runs --volume pictures --limit 5
```

Runs are listed most-recent-first. `--limit 0` shows all of them.

Under agent cadences the list is dominated by no-ops — one row per
(volume × destination) per tick that found nothing to do. Two filters cut through
it:

```sh
squirrel runs --failed     # only failed, refused, aborted, or partial
squirrel runs --changes    # hide clean no-ops
```

`--changes` keys on how many files a run actually *changed*, which is not the
same as how many it considered: a destination push or an index run counts everything
it examined. Runs recorded before that count existed are shown rather than
folded — their change count is unknown, and squirrel does not guess.

## Run statuses

| Status | Meaning |
|---|---|
| `running` | In flight. |
| `success` | Completed. An index run read every file that didn't vanish while it worked. |
| `partial` | Completed, but not with every file: an index run couldn't read one, which its error names, some failed, a sync to a machine could not fetch a file, or that machine has [a newer version](/squirrel/guides/peer-sync/#an-old-copy-never-replaces-a-newer-version) of one, or [other edits of it](/squirrel/guides/peer-sync/#the-same-file-edited-on-two-machines). |
| `failed` | A mid-flight failure. The error is recorded on the row. |
| `refused` | A preflight refusal: a missing `.squirrel-volume` marker, a format guard, or anything else that stops a sync before it starts, such as a volume `path` in the config that differs from the index. The run row exists so the refusal is visible in the audit trail, `squirrel status` and the TUI, not only on the agent's stderr. A dry run records none, and neither does a sync that another run blocks, or one of a volume that no index run has seen yet. |
| `aborted` | A run stopped before it completed: a `squirrel index` or `squirrel sync` that was cancelled, as by Ctrl-C or by stopping the agent, or one whose [process is gone](#runs-of-a-killed-process) without having ended it. A cancelled sync is recorded once its push has returned: it stays `running` while a call to the destination hangs, and after the push gave up on a call that has not returned. A `squirrel verify` stopped with Ctrl-C counts as one whose process is gone. |

A `refused` run consumes its cadence window like any other terminal status, which
is what backs the scheduler off a dead destination instead of re-minting an
identical refusal every tick. `aborted` is deliberately excluded: a run stopped
mid-flight never completed, so the cadence re-attempts it.

## Run kinds

| Kind | Written by |
|---|---|
| index | `squirrel index` (and the [agent](/squirrel/guides/agent/) on cadence) |
| sync | `squirrel sync` |
| restore | `squirrel restore` |
| audit | `squirrel verify`, `squirrel restore --whole-computer` and `squirrel db restore` (a `recover-index` audit row in the index they install), `squirrel runs fail` (a `manual-fail` audit row), [`squirrel tombstone` with a path](/squirrel/reference/cli/#squirrel-tombstone) (a `tombstone` audit row, and an `alarm-clear` row for each alarm it ends), [`squirrel delete`](/squirrel/reference/cli/#squirrel-delete) and [`squirrel replace`](/squirrel/reference/cli/#squirrel-replace) (a `delete` audit row, with the files counted on the run), a matching [recovery kit check](/squirrel/reference/cli/#squirrel-key-check) (a `kit-check` audit row), and the [agent](/squirrel/guides/agent/) [reloading its config](/squirrel/guides/agent/#config-edits-apply-themselves) or latching the part of an edit that still needs a restart |
| offload | `squirrel offload` (`kind='offload'`) |

These five are the whole set. `verify` in particular is **not** a kind of its
own — a verify pass is recorded as an `audit` run carrying the destination or
machine and its counters.

## Run numbers

Runs are numbered from 1, and each index counts its own. Destinations and other
machines remember these numbers, so an index that went back in time must not
give one out again. [`restore --whole-computer`](/squirrel/guides/disasters/) and
[`db restore`](/squirrel/reference/cli/#squirrel-db-restore) install an older
index, and a [restore](/squirrel/guides/restore/) into a folder that is new to
the index may be rebuilding a lost machine. Their runs take the current time in
seconds since 1970 as their number, unless the index is already past it. Later
runs count on from there, so a number such as `1798372800` is expected. A restore
from another machine takes the time only once that machine's list has arrived, so
one that gets no list leaves the numbers where they are.

A machine refuses a sync whose run number isn't above the last one it saw from
the sender, before it takes any file. That happens when the sender's index was
replaced by hand, or when two machines use one `node_name`. For the first, run
`squirrel db backup --to <file>` and then `squirrel db restore <file>` on the
sender.

## Runs of a killed process

A run whose process was killed, or ended by a crash or a power cut, reads
`aborted` at once in `squirrel runs`, `squirrel status` and the TUI. Squirrel
records its end by itself:

- A command or the agent that finds such a run in the way of its own start, or an
  earlier one of the same work, ends it and goes on. The next sync of a folder after a killed index run just starts.
- The agent ends all of them when it starts.

The row keeps the reason, and the run's audit trail gets an `abort` entry. Until
then the run is shown without an end and a reason.

The process of a running run holds a lock of the operating system for as long as
it works, so squirrel never takes a working run for a dead one, and leaves one
whose lock it can't ask for alone. The locks are empty `….run-….lock` files next
to the index database. Leave these files in place.

## Ending a run by hand

For a process that hangs, end the process. Where that isn't possible, as for a
[sync from another machine](/squirrel/guides/peer-sync/#when-a-sync-stops-halfway)
which the agent is receiving, mark the run failed:

```sh
squirrel runs fail <id>
```

Only runs currently in status `running` may be failed. This writes a
`manual-fail` audit row and preserves the running row's file count — nothing in
the audit trail is erased. A run whose process is gone, which `squirrel runs` shows as
`aborted`, is recorded as `aborted`, and the command says that its process was gone.

A run that has ended records no more files. Should its process still be alive, an
index run stops with an error and a sync from another machine fails when it
closes. Run it again.

The run of an offload can't be failed while its process works.

## Durability version vectors

Each destination's durability is tracked as a **version vector** — per origin
node, the highest run whose content is confirmed durable at that destination. The
[offload gate](/squirrel/guides/offloading/) and
[peer sync](/squirrel/guides/peer-sync/) both operate on these vectors: offload
reads the ones this machine recorded itself to decide what is safe to delete
locally, and peer-sync exchanges them so `status` shows a target only a peer
pushes to.
