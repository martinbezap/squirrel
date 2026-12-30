---
title: Configuration reference
description: Every config key — top-level, volumes, hooks, destinations (all types), packed knobs, and backups — in one place.
---

Squirrel reads a single TOML file (`~/.squirrel/config.toml` by default; override
with `--config` or `$SQUIRREL_CONFIG`). Unknown fields, missing required fields,
and unset environment variables are rejected at load time.

Any secret field accepts either a literal string or an inline `{ env = "VAR" }`
table resolved at load time.

## Top level

| Key | Required | Meaning |
|---|---|---|
| `db` | in a named config | Path to the SQLite index database. Default `~/.squirrel/index.db`. A config named with `--config` or `$SQUIRREL_CONFIG` has to set it unless `--db` names the index. |
| `node_name` | no | This host's identity for [peer sync](/squirrel/guides/peer-sync/), and the origin recorded on content it indexes. Defaults to the machine's hostname. |

## `[volumes.<name>]`

| Key | Required | Meaning |
|---|---|---|
| `path` | yes | Absolute (or `~`-relative) root directory of the volume. |
| `sync_to` | no | List of destination names to push to. |
| `sync_every` | no | Duration; the [agent](/squirrel/guides/agent/) syncs this volume to every target in `sync_to` on this cadence. Absent = no scheduled sync. |
| `index_every` | no | Duration; cadence for *standalone* index passes between syncs (a sync indexes first anyway). Absent = no extra indexing. |
| `offload_requires` | no | List of targets whose durability must cover a file before its local bytes may be [offloaded](/squirrel/guides/offloading/), removed here to free up space. A volume without this key refuses to offload. Right before it deletes, `offload` [looks at each named destination](/squirrel/guides/offloading/#a-required-destination-is-looked-at) and [asks each named node](/squirrel/guides/offloading/#a-required-node-is-asked), so they have to be there. Each named node is also [asked again later](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file) about the files offloaded on its word. Name targets this machine syncs to: only its own syncs and verify passes free a file, so a target it has never pushed the volume to refuses every file. While the list holds a name declared neither as a destination nor as a node, `offload` stops with an error. Naming a kopia destination is a config error: it can't produce evidence the gate accepts. |
| `offload_max_evidence_age` | no | Duration; a target whose durability evidence was last re-verified longer ago than this, or is dated ahead of this machine's clock, refuses the offload. Default disabled. |

### `[volumes.<name>.hook]`

| Key | Required | Meaning |
|---|---|---|
| `command` | yes | Argv list, exec'd without a shell (e.g. `["kopia", "snapshot", "create", "."]`). |
| `timeout` | no | Per-invocation timeout. Default `1h`. |
| `interval` | no | Also fire on this cadence, regardless of change. Omit for on-change only. |

See [Hooks](/squirrel/guides/hooks/).

## `[destinations.<name>]`

### Common keys

| Key | Applies to | Meaning |
|---|---|---|
| `type` | all | `local`, `sftp`, or `kopia`. The cloud types `s3`, `b2` and `gcs` are refused: they wait for squirrel's own cloud transport. |
| `root` | all | Base path at the destination. Two destinations of one `type` can't have the same one; on `sftp` that means on the same `host`, `port` and `user`. |
| `encrypted` | `local`, `sftp` | Required on `sftp`, optional on `local` (default `false`), refused on `kopia`, whose repositories kopia encrypts itself. `true` needs `layout = "packed"` and [encrypts](/squirrel/layouts/encrypted/) every file squirrel writes there with the key file, `key.txt` beside the config file. With `false`, whoever can read the destination can read your files. |
| `layout` | `local`, `sftp` | `mirror` (default) or `packed`. |
| `concurrency` | `local`, `sftp` | How many files a push writes at once (optional; a positive integer). The default is `4` on `local` and `8` on `sftp`, where every file in flight shares one SSH connection; lower it for a slow disk or USB bridge, or a server that answers one request at a time. |

### `local`

| Key | Meaning |
|---|---|
| `root` | Local directory, may start with `~/`. Requires a `.squirrel-volume` marker (see [first use](/squirrel/guides/syncing/)). |

### `sftp`

| Key | Meaning |
|---|---|
| `host` | Server hostname. |
| `port` | SSH port as text, such as `"2222"` (optional; `"22"` when omitted). |
| `user` | SSH user. |
| `password` | Secret (literal or `{ env }`). |
| `key_file` | Path to a private key file, as an alternative to `password` (optional; a leading `~/` is expanded). A passphrase-protected key goes through ssh-agent instead. |
| `root` | Base path on the server. |
| `known_hosts_file` | Path to a known_hosts file holding the server's host key (a leading `~/` is expanded). |
| `host_key_algorithms` | Space-separated list pinning accepted host-key algorithms (optional). |

With neither `password` nor `key_file` set, squirrel logs in with the keys of the
running ssh-agent (`SSH_AUTH_SOCK`).

Squirrel connects to the server itself and **always checks its host key**,
against `known_hosts_file` or `~/.ssh/known_hosts` when that is unset. A server
whose key the file does not hold is refused; the message gives the key's
fingerprint and the known_hosts line that trusts it, to add once you have
confirmed it. A key that differs from the pinned one is refused too. Unless
`host_key_algorithms` is set, squirrel asks the server for the key types the file
holds for it. A mirror rejects `hash_algo`, since it runs no command on the
server.

### `kopia`

| Key | Meaning |
|---|---|
| `root` | Kopia repository path, may start with `~/`. |
| `password` | Repository password (passed to kopia via environment). |
| `verify_files_percent` | Percentage in (0, 100] of each new snapshot's files that `kopia snapshot verify` reads back. Default `10`. Zero is rejected: a sync counts as verified only when kopia reads some files back. |

A `kopia` destination rejects `--dry-run`. See
[Kopia](/squirrel/layouts/kopia/).

## Packed knobs

For `layout = "packed"` destinations, apart from `hash_algo`, `verify_every` and
`verify_warn_after` as noted. See [Packed](/squirrel/layouts/packed/).

| Key | Applies to | Default | Meaning |
|---|---|---|---|
| `hash_algo` | packed sftp | `sha256` | Which server-side hash the [fingerprint](/squirrel/guides/verification/) uses. It names the command squirrel runs on the server — `md5` (`md5sum`), `sha1` (`sha1sum`), `sha256` (`sha256sum`) or `blake3` (`b3sum`) — and squirrel checks its answer against the bytes it sent. |
| `pack_threshold` | packed | — | Files smaller than this are packed; at/above land as objects (e.g. `1MiB`). `1B` stores every non-empty file as an object. |
| `pack_size` | packed | `128MiB` | Target size of one pack before it is closed. |
| `zstd_level` | packed | `3` | zstd compression level, `1` fastest … `4` best. |
| `verify_every` | packed, mirror | `168h` in `offload_requires`, else off | Cadence for the agent to re-check what squirrel recorded storing on this destination — objects and packs against their upload fingerprints, a mirror's copies by size, mtime and content — the same pass as [`squirrel verify`](/squirrel/guides/verification/), recorded as an `audit` run. Falls back to `[agent] verify_every`, and then to a week for a destination that a folder names in [`offload_requires`](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked). It changes nothing stored on the destination; on an sftp mirror it writes a few random bytes under `.squirrel-staging/` and removes them. Rejected on `kopia`, where squirrel keeps no records of what was stored. |
| `verify_warn_after` | packed, mirror | `720h` | How long the destination may hold [offloaded files](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked) without a successful check before [`status`](/squirrel/reference/cli/#squirrel-status) turns amber. Falls back to `[agent] verify_warn_after`. Rejected on `kopia`. |

## `[backups]`

Automatic [index snapshots](/squirrel/configuration/index-snapshots/). Absent
table = enabled with these defaults.

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `true` | Local snapshot-on-sync. `false` disables both halves. |
| `dir` | `<dir of db>/backups` | Local snapshot directory. |
| `keep` | `7` | Local snapshots kept, one per `squirrel sync` run, or per pair under the agent (rotation; `0` = keep all). |
| `cloud` | `true` | Ride a copy along to each destination. |
| `cloud_keep` | `7` | Snapshots kept per `<dest>/<volume>/.squirrel-index/` (`0` = keep all). |

## `[agent]`

Required to run [`squirrel agent`](/squirrel/guides/agent/). Configures the
unattended cadence (`index_every`, `sync_every`), scheduled audits, and an
optional agent-specific `db` path (which takes precedence over the top-level `db`
when the agent runs).

`listen` is optional. When set (e.g. `0.0.0.0:8443`), the agent binds an HTTP
server for peer syncs and the health endpoint, and a bearer token is required.
When omitted, the agent runs its schedulers only — the *listener-less* mode for
cadence-only machines that never receive peer syncs; `[agent.auth]` is then
optional. See [The agent](/squirrel/guides/agent/#listener-less-cadence-only-machines).

| Key | Required | Meaning |
|---|---|---|
| `listen` | no | Bind address, e.g. `0.0.0.0:8443`. Omit for listener-less, scheduler-only mode (above). |
| `db` | no | Agent-specific index path; wins over the top-level `db`. |
| `tls.cert` | no | Path to the agent's TLS certificate. Set together with `tls.key`; generate both with [`squirrel agent cert`](/squirrel/guides/agent/). Absent = plain HTTP. |
| `tls.key` | no | Path to the matching private key. |
| `auth.token` | with `listen` | Shared bearer token. Required only when the agent binds an HTTP surface. |
| `auth.peers.<name>.bearer` | no | Per-peer bearer token this agent accepts from node `<name>`. Must equal that node's `[nodes.<this node>].auth.bearer`; [`squirrel node pair`](/squirrel/guides/peer-sync/) emits both halves so they match by construction. |
| `scan_interval` | no | Drift-scan cadence over every hosted volume. Off when absent. |
| `scan_strategy` | no | `shallow` (default) or `deep` (re-hash everything — bit-rot detection). |
| `verify_every` | no | Fleet-wide default verify cadence applied to every packed or mirror destination that declares no `verify_every` of its own, and to every node in [`offload_requires`](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked). When absent, the destinations and nodes named there are checked every `168h` and the others never. |
| `verify_warn_after` | no | Default `verify_warn_after` of every packed or mirror destination that declares none of its own, and the one of every node. `720h` when absent. `status` reads it with or without a running agent. |

## `[nodes.<name>]`

A peer that runs its own agent. See [Peer sync](/squirrel/guides/peer-sync/).

| Key | Required | Meaning |
|---|---|---|
| `endpoint` | yes | Peer's sync-API URL, e.g. `https://nas.home:8443`. When the machine [gets a new address](/squirrel/guides/peer-sync/#a-new-address-or-a-new-machine), change it here. |
| `auth.bearer` | yes | Bearer token this node presents to the peer. |
| `tls.cert_fingerprint` | no | `sha256:<hex>` pin for the peer's self-signed cert. |
| `dedup_strategy` | no | `copy` (default) or `off`. |
| `pull_durability_every` | no | Cadence for the agent to pull this peer's durability vectors (the same merge as [`squirrel peer-sync pull-durability`](/squirrel/guides/peer-sync/)), so that what `status` shows about the peer's destinations has its own clock. Lets a **receive-only** node (one this machine never syncs *to*) keep that current unattended. The agent never rewinds a watermark. Off when absent. |

### One address, one trust anchor

`endpoint` is the whole of a peer's reachability. The plan is negotiated
over it and the bytes are streamed over it, on the same TLS connection
with the same bearer token and the same optional certificate pin — so
whatever you can verify about the peer's identity covers the transfer too.

Earlier versions also needed a `path`: an SMB/NFS mount point or remote
prefix naming where *this* machine wrote bytes for the peer. It was
a separate contract squirrel could only half-check — it could stat the
local end, but a directory that existed and was not actually the peer's
storage looked identical to a correct one, and bytes landed somewhere the
peer never saw. That key is gone. A config that still carries it is
rejected at load time so the line gets deleted rather than silently
ignored:

```
nodes.nas: path is obsolete: peer syncs now stream bytes over the node's endpoint, so there is no separate byte-path to configure — delete the line
```

Both sides must be running a squirrel that speaks peer-sync protocol v4 or
later. An older peer is refused with an upgrade instruction rather than
negotiated down: there is no byte-path left to fall back to, so continuing
would plan a sync, move nothing, and fail every path at verification.
