---
title: Terminal UI
description: The trust surface — answer "am I safe?" at a glance, with per-target coverage, durability, standing alarms, and unapplied config, plus live runs and an ncdu-style index browser.
---

`squirrel tui` opens an interactive terminal UI. Its job is to answer one
question without scrolling or drilling: **am I safe?**

```sh
squirrel tui
squirrel        # bare invocation opens the TUI when stdin/stdout are a terminal
```

`squirrel tui` always opens the TUI regardless of TTY state. A bare `squirrel`
invocation opens it **only** when both stdin and stdout are a terminal; otherwise
it prints help.

The window reads the config file again at each refresh of the dashboard, so a
folder you add, a new target or another port of the agent shows without a new
start. While the file does not load, the dashboard stays on the last config that
did and says so in one line, with the reason. The index is the one it opened:
start it again after you change `db`.

## The dashboard

The first screen is ordered by urgency — anything wrong appears above the
routine state, so a healthy fleet is a short screen.

- **Agent** — whether this machine's agent answers on the port `[agent] listen`
  names. With `[agent.tls]` the window accepts exactly the certificate in the
  `cert` file, so a self-signed one works and another one reads as down. An agent
  without `listen` has no port to ask, and the line says that.
- **Config drift** — shown right under the agent's health when a config edit is
  not fully in force. The [agent](/squirrel/guides/agent/) applies what it can
  on its own, so this line names what is left: the keys that still want a
  restart (*"the agent applied what it could and agent.auth.token still need a
  restart"*), why the file does not load, or both. It stands until
  the agent restarts or the old values are back, and the file loads, so neither a
  forgotten restart nor a config that stopped parsing can hide.
- **Key file** — on a machine with a key file or an
  [encrypted](/squirrel/layouts/encrypted/) destination, when something needs
  you: what is wrong with the key file, such as a key a kit check recorded that
  it lacks, or that other users can read it. With an encrypted destination it
  also reminds you when a
  [`squirrel key check`](/squirrel/reference/cli/#squirrel-key-check) is due: the
  last one is 30 days old, there is none, or the file holds a key no check has
  seen. The reminder changes no colour. A required destination that holds files
  sealed with a key no check has seen reads `DURABLE no` all the same.
- **Alarms** — standing per-destination alarms raised by a
  [verify](/squirrel/guides/verification/) mismatch, or by a sync that finds
  a copy lost that it can't write again. An alarm latches: it
  outlives the run that found it and stays until a clean pass, an explicit
  [`squirrel verify clear-alarm`](/squirrel/reference/cli/#squirrel-verify-clear-alarm) or a
  [tombstone](/squirrel/reference/cli/#squirrel-tombstone) for everything it lost
  clears it. A destination in alarm does not quietly go back to green on the next sync.
- **Live runs** — index and sync progress as it happens.
- **Coverage** — per volume, one row per configured target: role, last sync,
  state, durability, verify method, and evidence age, each cell coloured by
  severity. This is the per-(volume × destination) grid: a target that has been
  failing for a week cannot hide behind a fresh ✓ earned by a different one.
  Each volume's header line carries its index freshness and state
  [as in `squirrel status`](/squirrel/reference/cli/#squirrel-status), and offload readiness.
  A target whose sync was
  [interrupted](/squirrel/reference/cli/#squirrel-status) gets an amber line
  under the grid with the way on.
- **Fleet** — under each volume's grid, one row per *other* place it lives: the
  other machines as well as the destinations. Whether each is behind or ahead of
  this machine, how many files it lacks, offloaded ones (removed here to free
  up space) included, when it last
  changed, and when it was last verified. This is the answer to "where else does
  this volume live, and is any of it out of date" without walking to another
  machine — and it is the only place a machine that pushes *to* this one shows
  up at all, since no target row mentions it.
- **Offloaded files without a copy** — under the fleet rows, an amber line for the
  [offloaded files](/squirrel/reference/cli/#squirrel-status) that no configured
  destination or machine is proven to hold, and a muted one for those with a
  [tombstone](/squirrel/reference/cli/#squirrel-tombstone).
- **Edited and missing files of an archive** — a muted line
  [as in `squirrel status`](/squirrel/reference/cli/#squirrel-status).

Whatever needs a look at every file is counted in the background: offload
readiness, [`DURABLE`](/squirrel/reference/cli/#squirrel-status), the fleet
rows' `STATE` and `MISSING`, and the lines for offloaded, edited and missing files. A count starts as soon
as a run has started or ended, and otherwise 15 seconds after the last one.
Without a count from the last minute, and after a failed one, `DURABLE` and
`STATE` read `unknown`, `MISSING` reads `—`, and the volume's dot is not green.

A refresh that fails leaves the last dashboard up with the error above it. After
a minute without a good one, the error stands alone, so that nothing old looks
current.

The coverage panel and
[`squirrel status`](/squirrel/reference/cli/#squirrel-status) render the same
facts from the same query layer and go by the same config file, so a headless box
and a TUI never disagree about a file that loads, as long as they use the same
index. While it does not load, `status` fails with the reason, and the window goes
on with the last config that loaded.
Use `status` when you want an exit code; use the TUI when you want to look.

## Other tabs

| Tab | Key | What it shows |
|---|---|---|
| Dashboard | `1` | The "am I safe?" screen above. |
| Runs | `2` | The [audit trail](/squirrel/concepts/runs/), newest first — drill into an individual run and what it touched. After `db restore` or a whole-computer restore, a line under the list names the backup the index came from, as [`squirrel runs`](/squirrel/reference/cli/#squirrel-runs) does. |
| Volumes | `3` | Declared volumes, with `incomplete` or `failing` under last index where [the index is](/squirrel/reference/cli/#squirrel-status); browse the indexed tree **ncdu-style**, walking by size the way [ncdu](https://dev.yorhel.nl/ncdu) explores disk usage. |

:::note[Every row carries an "as of"]
Fleet rows describe another machine as of the last exchange with it, not as of
now. A peer that has gone dark reads as **unknown**, never as fine — the same
fail-closed stance the [offload gate](/squirrel/guides/offloading/) takes toward
stale evidence.
:::
