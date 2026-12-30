# squirrel

**Set up once, then trust.** Squirrel keeps your files safe — on one computer, or across every device you own — and proves it, so you never have to wonder.

Configure each machine once. From then on squirrel's agent owns the loop: indexing, syncing, verification, snapshots, and durability exchange all happen on their own cadences. A correct setup goes months without anyone typing a command — and loses nothing.

## Why squirrel

- **Set up once, then trust.** Install and configure a machine once. The agent handles indexing, syncing, verification and evidence exchange on their cadences. Every command squirrel has is either a deliberate change or a question you asked — never a chore it should have done for you.
- **One glance, one answer.** `squirrel status` and the TUI answer "am I safe?" for a volume everywhere it lives — every destination and every other machine: whether each is caught up, how far behind it is, whether it is durable, and when its evidence was last actually *verified*. Green means you can close the laptop. Anything else says what to do about it — and says it until you deal with it, because alarms latch instead of scrolling away.
- **Verified, not assumed.** Every upload is checked against what actually landed, and offsite copies are re-checked on their own schedule long after the transfer succeeded. "The upload didn't error" is not evidence; a fingerprint that still matches months later is.
- **Deleting locally never deletes the copy.** Squirrel never propagates a delete: removing a file locally leaves every durable copy where it is, and a destination keeps content the source no longer has. That is what makes freeing up space safe — `squirrel offload` removes local bytes *on purpose*, and only once the content is verified on every destination you required. The exception is a [kopia destination](https://martinbezap.github.io/squirrel/layouts/kopia/): kopia deletes old snapshots by its own rules, so squirrel never counts it for offload.
- **Nothing is ever lost.** Content is addressed by BLAKE3, so a hash ever observed stays retrievable. Mirrored and packed destinations are append-only, both sides of a sync conflict survive, and the audit trail is never auto-pruned.

Squirrel works the same at any size: one machine backing up to one destination, or many machines sharing several — local drives, network storage, an SFTP server somewhere else. Same config file, same commands. Add machines and destinations as you get them.

## Under the hood

Squirrel indexes a local file tree by BLAKE3 content hash and syncs it to one or more destinations — a local disk, an SFTP server, a kopia repository — and to other squirrel machines. Peer syncs are BLAKE3-verified end-to-end; every other destination is checked by the strongest comparison it supports, and the index records which one ran. Mirrored and packed destinations are append-only: a mirror moves the bytes it overwrites into `.squirrel-history/run-<id>/`, and a packed destination never rewrites a file.

## Principle

Squirrel indexes **content**, not paths. A BLAKE3 hash that has ever been observed stays retrievable — paths are observations of content, not the other way around. When content at a path changes, the prior row is flipped to `superseded` and a new row is inserted; the old hash is never rewritten in place. `squirrel query <hash>` will still find a hash whose path now holds different content.

The same principle extends to sync: a mirror preserves what a push overwrites under `<dest>/<volume>/.squirrel-history/run-<id>/`, and a sync to a mirrored or packed destination never deletes your files there, even when the local copy is gone.

## Install

### Prebuilt binary (no Go toolchain)

Each `vX.Y.Z` tag publishes cross-platform binaries on the [releases page](https://github.com/martinbezap/squirrel/releases). Download the archive for your OS/arch, verify it against `checksums.txt`, extract, and put `squirrel` on your `PATH`:

```
# Linux/macOS — adjust VERSION/OS/ARCH to the asset you downloaded:
tar -xzf squirrel_<VERSION>_<OS>_<ARCH>.tar.gz
sudo mv squirrel /usr/local/bin/
squirrel version
```

On Windows, download the `_windows_` `.zip`, extract `squirrel.exe`, and put it on your `PATH`.

`squirrel version` (and the agent's `GET /v1/health`) reports the exact release you installed, so you can pin or roll back to a known build.

### From source (Go toolchain)

```
go install github.com/mbertschler/squirrel/cmd/squirrel@latest
```

A source build reports its version as `0.0.0-dev` — the version is only stamped into the released binaries at build time.

Nothing else is needed: squirrel writes `local` and `sftp` destinations and talks to peers itself. Only a [kopia destination](#kopia-destinations) needs the `kopia` binary on your `PATH`.

## Configuration

Squirrel is configured via a TOML file at `~/.squirrel/config.toml` (override with `--config <path>` or `$SQUIRREL_CONFIG`). Every volume and destination squirrel touches must be declared there — there is no implicit "just point at a directory" mode.

```toml
db = "~/.squirrel/index.db"

[volumes.pictures]
path    = "~/Pictures"
sync_to = ["nas", "offsite"]

[volumes.docs]
path    = "~/Documents"
sync_to = ["nas"]

[destinations.nas]
type      = "sftp"
host      = "nas.local"
user      = "backup"
password  = { env = "NAS_PASSWORD" }
root      = "/srv/squirrel"
encrypted = false

[destinations.offsite]
type      = "sftp"
host      = "offsite.example"
user      = "backup"
key_file  = "~/.ssh/offsite"
root      = "/data/squirrel"
encrypted = true                 # needs a key: see Encryption below
layout    = "packed"
```

Supported destination types: `local`, `sftp`, and `kopia` (see [kopia destinations](#kopia-destinations)). Cloud object storage (`s3`, `b2`, `gcs`) is refused until squirrel has its own cloud transport. Secrets accept either a literal string or an inline `{ env = "VAR_NAME" }` table that is resolved at load time. Unknown fields, missing required fields, and unset env vars are rejected immediately — squirrel will not start a transfer to a misconfigured destination.

squirrel checks the host key of every sftp server against `known_hosts_file`, or `~/.ssh/known_hosts` when unset, and refuses a server the file does not hold. It logs in with `key_file`, `password`, or the keys in your `ssh-agent`. See [Destinations & secrets](https://martinbezap.github.io/squirrel/configuration/destinations/).

### Encryption

A [packed](#packed-destinations) destination on a `local` disk or an `sftp` server can be encrypted with one post-quantum key in the open [age](https://c2sp.org/age) format. Every file is encrypted before it arrives and the destination holds no key. Every `sftp` destination says `encrypted = true` or `encrypted = false`; what an unencrypted one holds, mirrors included, is readable to whoever can read it. A kopia destination is encrypted by kopia.

```sh
squirrel key new                              # shows the recovery kit; save it, paste it back
squirrel key check                            # compare the saved kit with the key file
squirrel sync pictures --to offsite --init    # first push, with encrypted = true in config
squirrel verify offsite
```

The key lives in `key.txt` beside the config file, on the machine that pushes. The **recovery kit** is a copy of that file in your password manager; lose both and nothing encrypted can ever be opened. A new machine also needs [what you keep beside the kit](https://martinbezap.github.io/squirrel/start/quickstart/#what-to-keep-in-your-password-manager). There, save the kit as `key.txt` and run `squirrel recover --from offsite --execute`. `status` and the TUI ask for a `key check` every 30 days.

More in [Quickstart](https://martinbezap.github.io/squirrel/start/quickstart/#set-up-an-encrypted-destination) and [Encryption](https://martinbezap.github.io/squirrel/layouts/encrypted/).

### Kopia destinations

A `kopia` destination pushes a volume into a local [kopia](https://kopia.io) repository — useful as a second, independently-verifiable backup format on another disk:

```toml
[destinations.mirror]
type     = "kopia"
root     = "/mnt/backup/kopia-repo"      # repository path
password = { env = "KOPIA_REPO_PASSWORD" }

[volumes.pictures]
path    = "~/Pictures"
sync_to = ["nas", "mirror"]
```

Squirrel drives the kopia binary as a child process: each sync connects to the repository at `root`, runs `kopia snapshot create` on the volume path, then `kopia snapshot verify` on the new snapshot. The repository password is passed to kopia via its environment, never on the command line, and the per-destination kopia config file lives next to squirrel's own config — your personal kopia configuration is never touched. The repository is **not** created automatically: the first sync to a new kopia destination must be run interactively once with `--init` (see [First use and the `.squirrel-volume` marker](#first-use-and-the-squirrel-volume-marker)).

How it differs from the other destinations:

- **kopia verifies its own content hashes**; whether a run counts as verified comes from kopia itself (a clean snapshot plus a passing `snapshot verify`). `--dry-run` is refused — kopia has no equivalent.
- **The `encrypted` key is refused**: kopia encrypts its repository itself. Keep the repository password safe; the repository is unreadable without it.
- **Restore goes through the kopia CLI** (`kopia snapshot restore`), since the repository is kopia's own format. `squirrel restore` refuses kopia destinations and says so.

### Packed destinations

By default a destination mirrors the volume's tree (see [Destination layout](#destination-layout)). A `local` or `sftp` destination can use the **packed** layout instead, an append-only store that names content by its BLAKE3 hash:

```toml
[destinations.archive]
type      = "sftp"
host      = "archive.example"
user      = "backup"
root      = "/data"
encrypted = false
layout    = "packed"
pack_threshold = "1MiB"   # smaller files are packed; this size and above land as objects
pack_size      = "128MiB" # target size of one pack before it is closed
zstd_level     = 3        # 1 fastest … 4 best
```

Large files land as `objects/<blake3>`, each content once per destination. Small files are bundled into immutable `packs/<pack-key>` tar.zst archives. Every run adds a placement map (`packs/map-<run>`) and, per volume, a manifest segment (`<volume>/index/run-<run>`). On an encrypted destination every one of these names, and each volume's directory, is a keyed hash. Each file is staged, checked and only then renamed onto its name, never over a file already there. `--dry-run` previews the push, and `squirrel restore` checks every file against its BLAKE3. The formats are simple enough to [recover without squirrel](https://martinbezap.github.io/squirrel/reference/formats/#disaster-recovery-without-squirrel). More in [Packed](https://martinbezap.github.io/squirrel/layouts/packed/).

### Offsite verification (`squirrel verify`)

```
squirrel verify archive
squirrel verify            # every packed destination, mirror and machine
```

On a `local` disk `verify` reads a packed destination's objects and packs back through BLAKE3; on an sftp server they are hashed again by the server's `sha256sum` (or the command `hash_algo` names). On an encrypted destination it compares the encrypted files without decrypting them, and checks that the key file holds the keys each file needs. A mirror's copies are checked by size, mtime and content: an sftp server with `sha256sum` and `xargs` hashes every one again, and otherwise a tenth of the bytes is read back each pass. A packed destination on a server that runs no hash command still takes your files, but squirrel can only check that they are there, and they never count toward [offload](#offloading), even if the server gets a hash command later. A machine under `[nodes]` is asked whether it still holds the offloaded files, removed here to free up space because it had them. A mismatch latches an alarm. See [Offsite verification](https://martinbezap.github.io/squirrel/guides/verification/).

### Offloading

`squirrel offload` deletes the **local** copy of files whose content is provably stored on every target the volume's offload policy requires — never a blind delete. It is the only squirrel command that deletes user data.

```toml
[volumes.pictures]
path                     = "~/Pictures"
sync_to                  = ["usbdisk", "offsite"]
offload_requires         = ["usbdisk", "offsite"]
offload_max_evidence_age = "720h"   # optional; default disabled
```

`offload_requires` is the explicit per-volume policy: every named target's recorded durability must cover a file's content before its bytes may go, and a volume without the key refuses to offload entirely. The names share the flat destination/node namespace that `sync_to` uses. A file is offloaded only on proof this machine recorded itself, from its own syncs and verify passes, so name targets it syncs to. A record alone frees nothing: right before files are offloaded, each required destination is looked at and each required peer node is asked which of them it still has. What a peer reports about its destinations (`squirrel peer-sync pull-durability`) shows in `squirrel status` and frees nothing.

`offload_max_evidence_age` is an optional, opt-in defence-in-depth knob: when set, a target whose durability evidence was last *re-verified* longer ago than this (in wall-clock time) is treated as stale and refuses the offload, even when its version-vector coverage is sound. This stops the gate from trusting a destination that has been dead or unreachable for months on the strength of a claim never since re-confirmed. It is fail-closed — evidence with an unknown verification time (a row migrated from before the column existed, or one only ever touched without re-verification) is refused too. A fresh push or a clean verify pass re-stamps the evidence to now and clears the staleness; a write that carries no verification never refreshes the clock. The default is disabled (no maximum age).

```
squirrel offload pictures 2019/             # a subtree
squirrel offload pictures --older-than 90d  # by age (indexed mtime)
squirrel offload pictures . --dry-run       # print the gate decisions, touch nothing
```

Selectors are volume-relative paths/prefixes plus `--older-than` (combinable); selecting the whole volume takes an explicit `.`. The durability gate is evaluated per file against the durability version vectors in the local index: content with origin `(node, run)` passes for a target iff the target's recorded vector component for that node is ≥ `run`, for **every** required target. Files failing the gate are skipped and reported by target and cause, such as `no durability evidence yet` or `evidence is behind`, with the act that would clear each. Right before the files go, offload looks for each file's copy, object or pack on every required destination and asks every required peer node whether it still has the file, so both have to be there. `--dangerously-trust-last-sync` skips that, and a loss since the last sync then deletes the last copy.

Immediately before each unlink, squirrel re-verifies the on-disk bytes against the indexed row — size, mtime, and BLAKE3, with symlink-refusing traversal — and skips loudly on any difference: the disk is newer than the index, and unindexed bytes are never deleted. Offloaded files flip `present → offloaded` in the index under one `kind='offload'` run. The indexer treats an offloaded row's on-disk absence as expected (it never becomes `missing`), and re-acquiring the bytes (restore or copy-back) flips the row back to `present`.

### Hooks

A volume can declare a per-volume **hook** — a command the agent runs to nudge an external tool when the volume's content changes. squirrel stays tool-agnostic: it never learns what the command does (an upload, a second backup tool, a shell script — all the same to squirrel). It exec's the command **without a shell**, passes context through environment variables, and records only the generic outcome (exit code, timestamps). That generic outcome is the ceiling: only the built-in destination types report verification results; a hook's exit code never counts as one. (For kopia specifically, squirrel can own the snapshot end-to-end instead via a [kopia destination](#kopia-destinations).)

```toml
[volumes.pictures.hook]
command  = ["kopia", "snapshot", "create", "."]
timeout  = "30m"   # optional, defaults to 1h
interval = "24h"   # optional — also fire on this cadence (see below)
```

A hook fires on two triggers, both reusing the same command:

- **on change** — after every successful index run on the volume (which the agent runs on the `index_every` / `sync_every` cadence). This answers *"is the latest content backed up?"*. It keys off content settling, not off a sync to a remote, so a volume needs no `sync_to` destination for the hook to be useful.
- **on interval** — every `interval`, *regardless of whether anything changed*. This answers *"is the existing backup still intact?"*. Verification is orthogonal to change — bitrot happens to static data — so re-checks have to run on a clock. Omit `interval` to fire on-change only.

The command tells the two apart via `SQUIRREL_TRIGGER` (so a single command can back up on change and verify on interval). It is **best-effort**: a hook failure or timeout never fails or blocks the run that triggered it, and overlapping invocations for the same volume are skipped rather than stacked. The command receives:

| Variable | Meaning |
|---|---|
| `SQUIRREL_VOLUME` | volume name |
| `SQUIRREL_PATH` | absolute volume path |
| `SQUIRREL_RUN_ID` | the index run that triggered the hook (empty on the interval trigger) |
| `SQUIRREL_CHANGED` | `true`/`false` — whether the run observed changes (so the command can cheaply no-op); always `false` on the interval trigger |
| `SQUIRREL_TRIGGER` | `change` or `interval` |

Because the command is exec'd without a shell, the volume path is never string-concatenated into a command line. If you want shell features, make the command `["sh", "-c", "…"]` yourself. Recorded outcomes are visible via `squirrel hooks` and the TUI's Hooks tab.

> **Don't double-schedule verification.** If your external tool already runs its own verify on a timer (e.g. a cron/systemd job), don't *also* set `interval` for a verify command — two heavy passes will step on each other. Pick one driver: let squirrel schedule it (so the result lands in `squirrel hooks` / the TUI) **or** let the tool schedule it (maximum independence — verification keeps happening even when the agent is down), not both.

### Index snapshots

The catalog should be as redundant as the data it describes. After every successful sync, squirrel takes one `VACUUM INTO` snapshot of the whole index (a self-contained, `db check`-able `.db` file) to a **local tier** and — for syncs to a `local` or `sftp` destination — rides a copy **along to the destination**, under each synced volume's `.squirrel-index/`. The destination then holds the data *and* the index that explains it.

This is **on by default, zero-config** — an absent `[backups]` table means it's enabled with the defaults below. Override or disable via:

```toml
[backups]
enabled    = true   # local snapshot-on-sync (default true)
dir        = ""     # local snapshot directory (default: <dir of db>/backups)
keep       = 7      # local snapshots kept (rotation; 0 = keep all)
cloud      = true   # ride a copy along to the destination (default true)
cloud_keep = 7      # snapshots kept per <dest>/<volume>/.squirrel-index/ (0 = keep all)
```

`enabled = false` disables both halves; `cloud = false` keeps the local snapshot but uploads nothing. Snapshots are named `index-<ISO8601>-run-<id>.db` — lexically sortable and traceable to the run that produced them. A snapshot is taken after each volume and destination pair syncs. Locally, each `squirrel sync` keeps only its last, so `keep` counts syncs (under the agent, which syncs one pair at a time, pairs); a snapshot or upload failure is surfaced as a warning but never fails the sync.

> **Privacy.** The ride-along payload is the *full global* `index.db` — paths and BLAKE3 hashes for **all** volumes (never file contents). An encrypted destination encrypts it like every other file. On any other `local` or `sftp` destination it lands in clear: whoever can read the destination can read your paths.

## Quickstart

Index a configured volume:

```
squirrel index pictures
```

Re-running `squirrel index` updates the index incrementally — new files are added, modified files re-hashed, and files no longer on disk are flagged as missing (rows are not deleted). Pass `--shallow` to skip re-hashing files whose `(size, mtime)` already match the stored row, or `--dry-run` to see what would change without writing to the database.

Sync a volume to its configured destinations:

```
squirrel sync pictures              # all destinations declared on pictures
squirrel sync pictures --to nas     # just one
squirrel sync                       # every (volume, destination) pair in config
```

Every push hashes each file with BLAKE3 as it sends it and refuses one that no longer matches the index. A `local` disk is then read back through BLAKE3, and a push to an sftp server with a hash command is confirmed by that command: both can be named in `offload_requires`. A mirror on a server without one is proven by `squirrel verify`, which downloads its copies. See [Syncing & first use](https://martinbezap.github.io/squirrel/guides/syncing/).

### First use and the `.squirrel-volume` marker

A `local` or `sftp` destination needs `--init` once for each volume, and a kopia repository once; without it squirrel refuses to create anything:

```
squirrel sync pictures --to mirror --init   # first time only
squirrel sync pictures --to mirror          # every time after
```

`--init` authorises the one-time first-use setup, by destination type:

- **`local`, `sftp`** — write a `.squirrel-volume` marker under the destination's volume directory. Every later sync **requires** that marker and refuses if it is missing (a missing marker after the fact almost always means the root is wrong — an unmounted disk, a typo, or the wrong server). A marker that names a *different* volume is always refused, with or without `--init`, and so is, on a packed destination, one written by another node: one machine pushes a volume there. The marker sits at the volume root in both layouts, and is filtered out of every transfer, comparison, and restore.
- **`kopia`** — permits `kopia repository create` when connecting finds no repository.

Why a flag rather than auto-create on first use: a missing marker (or a missing kopia repository) is ambiguous — it could mean "genuinely new" or "the destination I expect is unreachable right now." Auto-creating in the second case would mint a fresh **empty** target and record what lands in it as a good copy; on a `local` disk or an `sftp` server, `offload` could then trust it and delete the only local copy. Requiring `--init` keeps that irreversible "create a new target" step a one-time, human-driven act. In particular, **the agent/scheduler never passes `--init`**, so an unattended sync can never silently create an empty target on a transient outage.

Look up a file by its BLAKE3 hex hash:

```
squirrel query 26e70f0a438787ee143979a9b519a4a330ea21e0a23d31fcb47051e70b8fe5ad
```

Look up the row for a path:

```
squirrel query ~/Pictures/foo.jpg
```

List hashes that appear at more than one path, paths no longer on disk, or the full content history at a path:

```
squirrel query --duplicates
squirrel query --missing
squirrel query --history ~/Pictures/foo.jpg
```

List recent runs (most recent first):

```
squirrel runs
squirrel runs --volume pictures --limit 5
```

Open the interactive terminal UI to watch live runs, browse the index ncdu-style, and drill into individual run records:

```
squirrel tui
squirrel        # bare invocation opens the TUI when stdin/stdout are a terminal
```

## CLI reference

```
squirrel index   <volume>            [--shallow] [--dry-run] [--workers N] [--progress]
squirrel sync    [<volume>]          [--to DEST] [--dry-run] [--init] [--progress]
squirrel verify  [<destination or machine>]
squirrel key new
squirrel key check
squirrel recover --from DEST         [--execute]
squirrel offload <volume> [path...]  [--older-than DUR] [--dry-run]
squirrel query   <hash-or-path>      [--history]
squirrel query   --duplicates
squirrel query   --missing
squirrel runs                        [--volume NAME] [--limit N]
squirrel volumes
squirrel tui
```

| Flag        | Default                       | Meaning                                                          |
| ----------- | ----------------------------- | ---------------------------------------------------------------- |
| `--config`  | `~/.squirrel/config.toml`     | TOML configuration file (env: `SQUIRREL_CONFIG`)                 |
| `--db`      | from config, else default     | SQLite database path; overrides `db` in config                   |
| `--shallow` | off                           | Skip re-hashing files whose size and mtime match (index only)    |
| `--dry-run` | off                           | Report what would change without writing                         |
| `--init`    | off                           | Authorise first-use destination bootstrap (sync only; see above) |
| `--workers` | `NumCPU()`                    | Number of hashing workers (index only)                           |
| `--progress`, `-P` | auto on a terminal     | Show a live, throttled progress line on stderr while `index`/`sync` run (files, bytes, rate, and — for sync — ETA); auto-enabled when stdout is a TTY, off for pipes/cron/the agent. `--progress=false` forces it off. The final summary line is unchanged. |

## Destination layout

Each mirrored destination (`layout = "mirror"`, the default) is a tree shaped like the local volumes:

```
<dest.root>/
  pictures/
    2024/cat.jpg
    .squirrel-history/run-7/2024/cat.jpg     # prior content of cat.jpg
    .squirrel-index/run-12                   # receipt for run 12
    .squirrel-index/index-20260604T120000.000Z-run-12.db   # global index snapshot (ride-along)
    .squirrel-staging/                       # in-flight writes
  docs/
    invoice.pdf
    .squirrel-history/run-9/invoice.pdf
```

`.squirrel-history/run-<run-id>/` holds the prior bytes of every file that sync run replaced, moved there first and never deleted. Each file is staged under `.squirrel-staging/`, whatever its path held moves into history, and the staged copy is renamed into place; each run leaves a receipt of its changes at `.squirrel-index/run-<id>`, and a mirror starts on a fresh or emptied root. History is filtered out of all subsequent comparisons so it does not grow listing time or get uploaded back. A directory literally called `.squirrel-history` in your source volume is also filtered (with a warning), to keep the reserved name out of the destination tree by accident.

`.squirrel-index/` holds the index snapshots ridden along after each successful sync (see [Index snapshots](#index-snapshots)). Like `.squirrel-history`, it is filtered out of all sync and restore transfers and from peer-sync, so a snapshot is never mistaken for user content.

A [packed destination](#packed-destinations) holds shared `objects/` and `packs/` directories at its root and `index/` under each per-volume directory instead of a mirrored tree (plus the same `.squirrel-index/` ride-along).

## Notes

- Hash: BLAKE3-256 via `github.com/zeebo/blake3`. Stored as a 32-byte `BLOB` in the `blake3` column. The CLI accepts and prints hex.
- Storage: SQLite via the pure-Go `modernc.org/sqlite`. WAL mode is enabled at open. Older databases auto-migrate forward on first open.
- Symlinks are skipped during indexing.
- Sync never deletes your files from a mirrored or packed destination. Files removed locally remain there.
- The `runs` table is never auto-pruned; the run history is an audit trail and any retention is explicit and operator-driven only.
