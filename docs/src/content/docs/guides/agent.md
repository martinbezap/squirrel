---
title: The agent
description: Run squirrel unattended — an HTTP server for peer syncs and cadence-driven index and sync.
---

`squirrel agent` runs squirrel unattended: an HTTP server for peer syncs and
cadence-driven index and sync. It is how you keep an index fresh and backups
flowing without running commands by hand.
To start it with the computer, see [Let it run](/squirrel/start/hub-and-laptop/#5-let-it-run).

```sh
squirrel agent
```

The agent requires an `[agent]` block in config.

## What the agent does

- **Cadence-driven index/sync** — runs [`index`](/squirrel/guides/indexing/) and
  [`sync`](/squirrel/guides/syncing/) on the configured cadence
  (`index_every` / `sync_every`).
- **Full index** — with `[agent] full_index_every`, indexes every folder
  [reading every file](/squirrel/guides/indexing/#reading-every-file-on-a-schedule),
  which finds what a disk damaged.
- **Scheduled verify** — re-checks each encrypted destination's recorded objects
  and packs against their fingerprints, and each mirror's recorded copies, on its
  `verify_every` cadence (per-destination, or
  an `[agent]` default) — the same pass as
  [`squirrel verify`](/squirrel/guides/verification/), recorded as an `audit`
  run. A destination that a folder names in
  [`offload_requires`](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked)
  is checked once a week without any setting. So is a machine under `[nodes]`
  named there, which the agent
  [asks about the files offloaded on its word](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file).
  Offloaded files are the ones removed here to free up space. The cadence counts
  from the last successful check, whether the agent ran it or you did with `squirrel verify`,
  and it carries over a restart. A newly started agent checks a destination right
  away if a check of it has failed, or the index was restored, since its last
  successful check. A check of the agent's that fails, on a disk not plugged in say, is tried again after 24
  hours, or after the cadence where that is shorter. Offsite bitrot
  detection stops depending on anyone typing it. One check runs at a time,
  beside the indexes, syncs and pulls, so a check of a large disk holds none of
  them up, and the next destination that is due follows when it ends. A check
  that finds [another one of the destination running](/squirrel/guides/verification/#one-check-of-a-destination-at-a-time)
  is logged as `scheduler.skipped` and stays due for the next tick.
- **Scheduled durability pull** — refreshes what a peer reports about its
  destinations on its `pull_durability_every` cadence, independent of any sync,
  so [`status`](/squirrel/reference/cli/#squirrel-status) on a receive-only node
  stays current unattended.
- **HTTP server** — exposes a health endpoint, which the
  [TUI](/squirrel/guides/tui/) asks whether the agent runs, and serves peer
  syncs. Only when `[agent] listen` is set (see below).
- **Config reload** — notices when the config file on disk stops matching the
  one it is running, applies what it can without a restart, and says on every
  surface which part of the edit a restart still owes (see below).

## One slow destination cannot stall the rest

Syncs are dispatched **per destination**, so an offsite server that has gone dark
does not hold up local NAS→HTPC replication behind it. Two bounds keep a sick
destination from occupying its own worker forever:

- an sftp destination has a one-minute connect and handshake limit, so a dead
  server fails rather than hanging;
- a **stall timeout** (10 minutes without progress by default) covers the case
  those miss — an endpoint that is live but stuck, accepting the connection and
  then never moving bytes.

A pair that is already syncing when its cadence comes round again is skipped and
logged, not queued up behind itself.

A sync that can't start, because the volume's `path` in the config differs from
the one in the index, say, is recorded as a
[`refused`](/squirrel/concepts/runs/#run-statuses) run.
[`status`](/squirrel/reference/cli/#squirrel-status) shows it, and the agent
tries again after the cadence.

## Config edits apply themselves

Edit the config file and save it. Within a minute the running agent is using it
— no restart, no command, nothing to remember.

The agent hashes the config file's contents at load and re-reads that file every
minute. When the bytes on disk stop matching the ones it is running it loads the
file, works out what changed, and adopts what it can. **It compares content, not
timestamps**: a rewrite that produces identical bytes — `touch`, an editor
saving an unmodified buffer, a configuration-management tool re-rendering the
same template — is not a change and does nothing at all.

The [key file](/squirrel/layouts/encrypted/) needs no reload at all: squirrel
reads it each time it opens an encrypted destination, so a new key is used at the
next push. It is readable only by its owner, so run `squirrel key new` as the
user the agent runs as.

### What reloads, and what still wants a restart

The line is between what the agent *does* and what the agent *is*.

**Reloaded in place** — policy the agent consults on its next tick:

| Config | Effect of a reload |
|---|---|
| `[volumes.*]` | Added, removed, repathed; new `sync_every` / `index_every` cadences arm on the next scheduler tick, and the peer-sync endpoints host a new volume immediately |
| `[destinations.*]` | Added, removed, retuned |
| `[nodes.*]` | Added, removed, re-addressed; a new `pull_durability_every` arms on the next tick |
| `[backups]` | Applies to the next snapshot-on-sync |
| `ignored_names` | Applies to the next index run, sync and peer-sync session |
| `[agent] full_index_every`, `verify_every`, `verify_warn_after` | The cadences are re-resolved per tick; `status` reads the limit from the file itself |

**Restart required** — the shape of the process itself, which cannot change
under a running listener or an armed loop:

| Config | Why |
|---|---|
| `[agent] listen`, `[agent.tls]` | Rebinding the HTTP surface under live peer syncs |
| `[agent.auth] token`, `[agent.auth.peers.*]` | Swapping the credentials in-flight requests are being authenticated against |
| `db`, `[agent] db`, `node_name` | The index handle is open and this node's identity is already recorded in it |

When an edit touches both halves, the agent applies the first half and latches a
**standing state** for the second — the same latch shape a
[verify](/squirrel/guides/verification/) alarm uses. Both
[`squirrel status`](/squirrel/reference/cli/#squirrel-status) and the
[TUI](/squirrel/guides/tui/) then name what is left:

```
config on disk has changed; the agent applied what it could and agent.auth.token still need a restart
```

That latch stands until you restart — or until the file's process-shaped keys go
back to what the running process actually bound, which is what happens if you
rotate a credential and then think better of it. A save that does not load, and
its repair, leave it standing: the agent compares what it started with to the
last file that loaded. If it can't write the latch to the index, it writes it at
its next check.

### A config that will not load never reaches the agent

The agent validates the whole file before it applies any of it. If the file no
longer parses or fails validation, **nothing** is adopted: the agent keeps
running the last configuration it knows works, and the latch says why.

```
config on disk has changed but could not be applied (parse …: …); the agent is still running the last config it loaded
```

When a restart is owed as well, the same line goes on with
`, and agent.auth.token still need a restart`.

Fix the file and the next check picks it up. A reload can never wedge the agent,
which is exactly why it is safe to do automatically.

:::note[Drift is not a config check]
The latch answers "is the running agent up to date with the file?", not "is the
file valid?" ahead of time. For the second question — does it parse, do the
`{ env = "…" }` secrets resolve, do the paths exist — run
[`squirrel config check`](/squirrel/reference/cli/#squirrel-config-check) before
you save.
:::

### In-flight work is never disturbed

A reload lands between scheduler ticks and between requests. A sync already
pushing when the config changed finishes against the policy it started with; a
peer-sync session already open keeps the volume it was opened for. Nothing is
cancelled, re-planned, or re-armed underneath itself — the new configuration
governs the *next* piece of work, not the one in progress.

### It is all in the audit trail

Every reload is recorded as an `audit` [run](/squirrel/concepts/runs/) naming
which config keys were applied and which are still pending, so "the agent
changed its own configuration at 02:14, and this is what it changed" outlives
the event. A latch raised for a pending restart is its own `audit` run, and the
clear is recorded against that same run — restart, revert, or reload, the trail
says which resolved it.

## One agent per index

One agent runs on an index. A second `squirrel agent` on the same index exits
with an error that says so and changes nothing, with or without a `listen`
address. The first holds a lock of the operating system on the empty file
`….agent.lock` next to the index database, so a killed agent holds nothing back.

## Runs of a killed process

At startup the agent marks every run whose
[process is gone](/squirrel/concepts/runs/#runs-of-a-killed-process)
[`aborted`](/squirrel/concepts/runs/#run-statuses), a status which, unlike the
others, does *not* consume the cadence window, so the work is tried again. It
leaves the runs of commands that still work alone, such as a `squirrel sync` or
`restore` you started by hand, and logs that. While it runs, it ends such a run
when the run stands in the way of its own work.

## A folder that isn't there

The agent indexes a folder right before it syncs it. When that index fails, as
for a disk that isn't plugged in, it records one `failed` run, and the sync
waits for `sync_every` as after a failed sync. Once the folder's
`.squirrel-volume` marker can be read again, the sync is due at once, within
half a minute. A folder that was never indexed has no marker yet, so there it is
enough that the folder can be read.

## Listener-less (cadence-only) machines

A machine that no other one dials — a roaming laptop that syncs to a hub, and
[gets the hub's new files and edits](/squirrel/guides/peer-sync/#new-files-and-edits-come-here-first) in
the same syncs — has no reason to run an HTTP listener. Omit
`[agent] listen` and the agent runs its schedulers (index and sync cadences)
**without binding a listener**; with no listener there is nothing to
authenticate, so `[agent.auth]` is optional too.

```toml
[agent]
# no `listen`: schedulers only, no HTTP server

[volumes.photos]
path       = "~/Pictures"
sync_to    = ["nas"]
sync_every = "1h"
```

When `listen` *is* set, behaviour is unchanged: the agent runs the schedulers
**and** the HTTP server (and then a bearer token is required). A listener-less
agent with no cadence has nothing to do and refuses to
start, rather than idling silently.

## Database path precedence

When run as the agent, the database path resolves as:

1. the `--db` flag,
2. `cfg.Agent.DB`,
3. `cfg.DB`,
4. the built-in default, only under the default config file: an agent started
   with `--config` or `SQUIRREL_CONFIG` needs one of the first three.

## The agent never bootstraps

:::caution[The agent never passes `--init`]
An unattended sync driven by the agent can never silently create an empty target
on a transient outage — [first-use bootstrap](/squirrel/guides/syncing/#first-use-and-the-squirrel-volume-marker)
is always a human-driven, one-time act with `--init`. This is a deliberate safety
property: it keeps the [offload](/squirrel/guides/offloading/) durability gate
from ever trusting a freshly minted empty destination.
:::
