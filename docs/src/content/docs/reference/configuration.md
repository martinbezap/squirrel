---
title: Configuration reference
description: Every config key — top-level, volumes, destinations (all types), pack size, and backups — in one place.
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
| `node_name` | no | This host's identity for [peer sync](/squirrel/guides/peer-sync/), and the origin recorded on content it indexes. Defaults to the machine's hostname. No destination may have the same name. |
| `ignored_names` | no | File names that Squirrel leaves alone in every folder, see [ignored names](#ignored-names). Default `[".DS_Store"]` on macOS, empty elsewhere. |

### Ignored names

```toml
ignored_names = [".DS_Store", "Thumbs.db"]
```

Each entry is one exact file name: no patterns, no paths, and none of Squirrel's own
`.squirrel…` names. It counts in every folder of every volume. `[]` ignores nothing. A
folder with such a name is indexed like any other.

A machine doesn't index a file with such a name, send it to a backup or another
machine, take it from one, restore it unless you name it, or offload it.

- **Entries it had already** leave the index with the next index run or sync. Nothing
  counts as missing or deleted, the files stay on every disk, and their old content
  stays recorded. An offloaded file keeps its entry. Copies in a backup stay there.
- **A name taken off the list** is listed as a new file by the next index run.
- **Each machine has its own list, so set the same one on all.** A sync that sends the
  hub a name which the hub ignores ends [partial](/squirrel/guides/peer-sync/).
- **A folder can stay behind.** A sync removes a folder that a deletion or rename
  elsewhere empties. Where only a `.DS_Store` is left in it, that file goes with the
  folder. Where a file with another ignored name is left, the folder stays.
- **On a hub, add only names that no machine has offloaded.** The hub stops listing its
  files of that name, so `restore --from` it can't bring them and `verify` reports them
  as lost, until the name is off the list again and the hub has indexed.

## `[volumes.<name>]`

| Key | Required | Meaning |
|---|---|---|
| `path` | yes | Absolute (or `~`-relative) root directory of the volume. |
| `sync_to` | no | List of destination names to push to. |
| `sync_every` | no | Duration; the [agent](/squirrel/guides/agent/) syncs this volume to every target in `sync_to` on this cadence. Absent = no scheduled sync. |
| `index_every` | no | Duration; cadence for *standalone* index passes between syncs (a sync indexes first anyway). Absent = no extra indexing. |
| `offload_requires` | no | List of targets whose durability must cover a file before its local bytes may be [offloaded](/squirrel/guides/offloading/), removed here to free up space. A volume without this key refuses to offload. Right before it deletes, `offload` [looks at each named destination](/squirrel/guides/offloading/#a-required-destination-is-looked-at) and [asks each named node](/squirrel/guides/offloading/#a-required-node-is-asked), so they have to be there. Each named node is also [asked again later](/squirrel/guides/verification/#a-machine-lost-an-offloaded-file) about the files offloaded on its word. Name targets this machine syncs to: only its own syncs and verify passes free a file, so a target it has never pushed the volume to refuses every file. While the list holds a name declared neither as a destination nor as a node, `offload` stops with an error. |
| `mode` | on a machine that receives syncs | `"archive"` or `"mutable"`: what a sync may do with a file that exists. There is no default, and a sync of a folder without one to this machine is refused. See [archive and mutable folders](/squirrel/guides/peer-sync/#archive-and-mutable-folders). |
| `mutable_names` | no | Only with `mode = "archive"`: patterns for what is mutable all the same, such as `["*.xmp", "previews/"]`. A pattern is compared with the file name alone. A pattern that ends in `/` is compared with the name of each folder above a file, and every file below such a folder is mutable. A `/` anywhere else is an error, and so is a folder pattern that starts with `.squirrel`. Case doesn't matter. `*`, `?` and `[...]` work as in a shell. |
| `offload_max_evidence_age` | no | Duration; a target whose durability evidence was last re-verified longer ago than this, or is dated ahead of this machine's clock, refuses the offload. Default disabled. |
| `keep_replaced_for` | no | Duration; how long a file that a sync [replaced](/squirrel/guides/peer-sync/#where-the-replaced-version-goes) or [deleted](/squirrel/guides/peer-sync/#deleted-files) here stays at least in the folder's `.squirrel-history/`. Default `"24h"`. `"0s"` removes it in the same sync, so what a program still writes into it is lost. It does nothing on a machine that others sync to: there the history stays for good. |
| `offload_min_age` | no | Duration; `offload` [leaves a file](/squirrel/guides/offloading/#a-file-that-changed-lately-stays) that changed less than this long ago. Default `"168h"`, seven days. `"0s"` frees a file of any age. A negative value is refused. `--older-than` takes its place. |

## `[destinations.<name>]`

### Common keys

| Key | Applies to | Meaning |
|---|---|---|
| `type` | all | `local` or `sftp`. The cloud types `s3`, `b2` and `gcs` are refused: they wait for squirrel's own cloud transport. |
| `root` | all | Base path at the destination. Two destinations of one `type` can't have the same one; on `sftp` that means on the same `host`, `port` and `user`. |
| `format` | `local`, `sftp` | Required, with no default. `mirror` keeps a folder tree you can open like any folder, readable to whoever can read the destination: see [Mirror](/squirrel/layouts/mirror/). `encrypted` stores encrypted [packs and objects](/squirrel/layouts/packed/) that only squirrel opens, with the key file, `key.txt` beside the config file: see [Encryption](/squirrel/layouts/encrypted/). |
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
holds for it.

## Pack size and verify cadence

`pack_size` is for `format = "encrypted"` destinations. `verify_every` and
`verify_warn_after` are for both formats. See
[Packs and objects](/squirrel/layouts/packed/).

| Key | Applies to | Default | Meaning |
|---|---|---|---|
| `pack_size` | encrypted | `128MiB` | Target size of one pack before it is closed. |
| `verify_every` | encrypted, mirror | `168h` in `offload_requires`, else off | Cadence for the agent to re-check what squirrel recorded storing on this destination — objects and packs against their upload fingerprints, a mirror's copies by size, mtime and content — the same pass as [`squirrel verify`](/squirrel/guides/verification/), recorded as an `audit` run. Falls back to `[agent] verify_every`, and then to a week for a destination that a folder names in [`offload_requires`](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked). It changes nothing stored on the destination; on an sftp mirror it writes a few random bytes under `.squirrel-staging/` and removes them. |
| `verify_warn_after` | encrypted, mirror | `720h` | How long the destination may hold [offloaded files](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked) without a successful check before [`status`](/squirrel/reference/cli/#squirrel-status) turns amber. Falls back to `[agent] verify_warn_after`. |

## `[backups]`

Where and how many copies of the index the automatic
[index snapshots](/squirrel/configuration/index-snapshots/) keep. Absent table =
these defaults.

| Key | Default | Meaning |
|---|---|---|
| `dir` | `<dir of db>/backups` | Local snapshot directory. |
| `keep` | `7` | Local snapshots kept, one per `squirrel sync` run, or per pair under the agent (rotation; `0` = keep all). |
| `cloud_keep` | `7` | Snapshots kept per `<dest>/<volume>/.squirrel-index/` (`0` = keep all). |

## `[agent]`

Required to run [`squirrel agent`](/squirrel/guides/agent/). Configures the
unattended cadences (`index_every`, `sync_every`, `full_index_every`) and an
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
| `full_index_every` | no | Duration; the agent indexes every volume [reading every file](/squirrel/guides/indexing/#reading-every-file-on-a-schedule), which finds damaged files, this long after the last index that did. Off when absent. |
| `verify_every` | no | Fleet-wide default verify cadence applied to every encrypted or mirror destination that declares no `verify_every` of its own, and to every node in [`offload_requires`](/squirrel/guides/offloading/#the-copies-of-offloaded-files-are-checked). When absent, the destinations and nodes named there are checked every `168h` and the others never. |
| `verify_warn_after` | no | Default `verify_warn_after` of every encrypted or mirror destination that declares none of its own, and the one of every node. `720h` when absent. `status` reads it with or without a running agent. |

## `[nodes.<name>]`

A peer that runs its own agent. See [Peer sync](/squirrel/guides/peer-sync/).

| Key | Required | Meaning |
|---|---|---|
| `endpoint` | yes | Peer's sync-API URL, e.g. `https://nas.home:8443`. When the machine [gets a new address](/squirrel/guides/peer-sync/#a-new-address-or-a-new-machine), change it here. |
| `auth.bearer` | yes | Bearer token this node presents to the peer. |
| `tls.cert_fingerprint` | no | `sha256:<hex>` pin for the peer's self-signed cert. |
| `pull_durability_every` | no | Cadence for the agent to [ask this peer what its destinations hold](/squirrel/guides/peer-sync/#what-the-other-machine-holds), so that what `status` shows about the peer's destinations has its own clock. Lets a **receive-only** node (one this machine never syncs *to*) keep that current unattended. The agent never rewinds a watermark. Off when absent. |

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

Both sides must run a squirrel that speaks the same peer-sync protocol, which is
v5. Any other is refused, with the advice to install the same version on both.
