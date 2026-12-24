# The reference setup

The canonical household squirrel is designed for. It is deliberately
expansive: five machines, three volumes, and every supported target
type in play — four peer nodes, `local`, `sftp`, and `kopia`
destinations, mirrored and packed layouts, an encrypted destination,
offload with relayed evidence. If the UX works here, the two-machine starter setup falls out
for free.

This is the yardstick for feature design, not just for the current UX
push: when proposing any change, place it in this household first —
which machine runs it, what it looks like from the other seats, and
what happens to it at each lifecycle checkpoint below.

## Machines

| Machine | Role | Storage | Squirrel role |
|---|---|---|---|
| **nas** | Synology/QNAP, always on, runs squirrel in a container | 8 TB | **Hub node.** Master copy of everything; receives peer-syncs; the only machine that talks to the offsites; runs the drift scans |
| **laptop** | Daily driver, roaming, often asleep or away | 512 GB | Edge node. Originates photos and docs; pushes to nas; offloads old photo years to reclaim space |
| **homepc** | Desktop at home, GUI, regularly on | 2 TB | Edge node. Originates photos and docs; pushes to nas; also mirrors to a USB disk (`local` destination) |
| **htpc** | Home theater PC on the TV, no GUI, always at home | 1 TB | Edge node, receive-only. Holds the media + photos it plays back; nas pushes to it; offloads what it no longer needs locally |
| **cloudbox** | Rented storage box: **SFTP access and `sha256sum`, no other programs** (Hetzner-Storage-Box-like) | 5 TB | `sftp` **destination** only — no agent, no index. Packed and encrypted: the offsite copy, and the one offload gates rest on |
| *(bucket)* **s3archive** | S3 bucket on an archive-ish tier | ∞ | **Waiting for squirrel's own cloud transport**: the cold, cheap, append-only second offsite. An `s3` destination is refused until then |

`cloudbox` holds nothing its operator can read. The nas encrypts every file
with one post-quantum key before it leaves ([native-crypt.md](native-crypt.md)),
and the names are keyed, so the box shows no path, no volume name and no
content hash. It still shows how many volumes and files there are, when each
landed and roughly how large they are.

The Synology-vs-QNAP question dissolves at this level: both run the
agent as a container with the volumes bind-mounted; every difference
(package manager, mount paths, port exposure) sits below squirrel.
What *does* matter is the fork the table encodes: the cloudbox cannot
run squirrel, so it is a dumb **destination**; the NAS can, so it is a
**node** — and since most bytes live there, it is the hub.

## The key and the recovery kit

Only the nas pushes to an encrypted destination, so only the nas has a key
file: `key.txt` beside its config, outside every volume. A copy of that file in
the household's password manager is the **recovery kit**. Beside it go what a
replacement nas needs to reach cloudbox: the nas config, the cloudbox login,
its host key line and every `{ env = … }` secret. The other machines need no
key: they rely on the evidence the nas relays, and restore from the nas.

Whether the kit is still there only a human can tell, so once the last
`squirrel key check` is 30 days old, the nas's `status` and TUI ask for one.

## Topology

```
 laptop ──peer-sync──▶ ┌─────┐ ──native──▶ cloudbox  (sftp, packed, encrypted)
 homepc ──peer-sync──▶ │ nas │ ··········▶ s3archive (waits for the cloud transport)
                       │     │ ──kopia───▶ kopia-mirror (2nd NAS volume)
 htpc  ◀──peer-sync──  └─────┘
   ▲                      │
   └──── durability evidence flows back out to the edges ────┘

 homepc ──native──▶ usb (local mirror, .squirrel-volume marker)
```

`native` is squirrel's own transport ([native-mirror.md](native-mirror.md)):
every `local` and `sftp` destination, in either layout.

Initiation direction follows availability: the intermittently-awake
machines (laptop, homepc) initiate toward the always-on nas; the nas
initiates toward the always-on htpc. A sleeping laptop can't be dialed,
so nothing ever tries.

## Volumes and flows

| Volume | Lives on | Flow | Offload |
|---|---|---|---|
| **photos** | laptop, homepc, htpc, nas (master) | laptop/homepc → nas → cloudbox + kopia-mirror; nas → htpc for TV slideshows | laptop offloads old years once nas + cloudbox hold them |
| **docs** | laptop, homepc, nas (master) | laptop/homepc → nas → cloudbox + kopia-mirror; homepc also → usb | never — small enough to keep everywhere |
| **media** | nas (master), htpc | nas → htpc; nas → cloudbox | htpc offloads watched items once cloudbox holds them |

Until the cloud transport the household has one offsite, cloudbox.
s3archive joins these flows as the second one.

Offload gates may name only targets that *produce durability evidence*.
Three shapes do: content-addressed and packed destinations (presence+size,
upgraded to content-verified by the scan-back fingerprint), a mirror squirrel
writes itself on a local disk — usb — which reads every copy back through
BLAKE3 before committing it and advances as `fingerprint-verified`, and peer
nodes the offloading machine itself pushes to (`peer-blake3`). A kopia
repository proves no file: kopia deletes old snapshots by its own rules, so a
file that is gone from the disk disappears from the repository too. Every other
**mirror** never yields evidence the gate accepts. The crypt mirror cloudbox is
written by rclone: the overlay
hides the content hash, so rclone compares by size+mtime (friction log F21),
and a plain rclone mirror's `--checksum` compare runs under the first hash
both backends support, never against the index's BLAKE3 (#211). A native sftp
mirror reads nothing back, and squirrel never puts its paths — the volume's
own file names — on a server command line. None of those keeps a fingerprint a
verify pass could upgrade. Naming one in `offload_requires` is therefore
rejected at config load as an unsatisfiable policy — fail-early, not the
wait-forever gate the walk hit with the laptop gating on the crypt-mirror
cloudbox.

A receive-only node (htpc) cannot credit its *upstream* peer, so its gate
rests on the offsite the hub pushes to, reached via the durability pull.
Media therefore also rides to cloudbox: an offloadable volume must live on
at least one evidence-producing target.

The offload story is the crown jewel and the reason this topology is
worth its complexity: the laptop never talks to cloudbox,
yet its offload gate requires it. The evidence arrives relayed —
nas pushes, records durability vectors, and the laptop pulls them over
the peer API. Content origin coordinates survive the hop (the laptop's
photos stay attributed to `(laptop, run)` even when nas forwards them),
which is exactly what the version-vector gate needs.

## The kopia leg: implementation independence

Every squirrel copy in the household — nas, htpc, cloudbox,
usb — is produced by the same walker, hasher, indexer, and upload
pipeline. A systematic squirrel bug (a walker silently skipping a
directory class, an indexer recording the wrong state) replicates
faithfully to all of them, and squirrel verifying itself cannot see it:
verification checks reality against squirrel's own beliefs. The
`kopia-mirror` destination is the one copy whose correctness does not
depend on squirrel being correct — a disjoint implementation walking
the same disk, with its own end-to-end verification (`snapshot
verify`) on every sync, recorded in squirrel's runs table like any
other destination.

The shared walker is literal: a mirror and a packed push both plan from the
index, so a file the indexer misses never reaches them. An independent walk of
the source is kopia-mirror's job alone, and it covers only photos and docs. A
periodic check comparing a plain directory walk with the index is the candidate
that would give every layout some of that back (native-mirror.md, decision 7).

Because its purpose is *implementation* redundancy, not geo redundancy
(cloudbox covers that), living on the nas's second
disk group is fine: independent, cheap, fast to restore from. It is
scoped to the irreplaceable volumes — photos and docs — and not to
media, which is large and replaceable.

The kopia leg is **first-class until squirrel is out of beta**, which
may take years. Dropping it is a deliberate amendment to this document
and requires, at minimum: point-in-time restore shipped, verification
running on an agent cadence, and years of proven operation.

## Per-machine configuration

Realistic sketches with real keys — these seed the testbed configs.
Secrets are `{ env = "…" }` throughout.

### nas — the hub

```toml
db        = "/volume1/squirrel/index.db"
node_name = "nas"

[agent]
listen        = "0.0.0.0:8443"
scan_interval = "168h"        # weekly drift scan over all volumes
scan_strategy = "shallow"
verify_every  = "168h"        # weekly offsite fingerprint re-check (F32),
                              # the agent-level default for every packed
                              # destination and mirror (here: cloudbox)
[agent.tls]
cert = "/volume1/squirrel/agent.crt"   # self-signed; peers pin the fingerprint
key  = "/volume1/squirrel/agent.key"
[agent.auth]
token = { env = "SQUIRREL_AGENT_TOKEN" }
[agent.auth.peers.laptop]
bearer = { env = "SQUIRREL_PEER_LAPTOP" }
[agent.auth.peers.homepc]
bearer = { env = "SQUIRREL_PEER_HOMEPC" }

[volumes.photos]
path       = "/volume1/photos"
sync_to    = ["cloudbox", "kopia-mirror", "htpc"]
sync_every = "6h"

[volumes.docs]
path       = "/volume1/docs"
sync_to    = ["cloudbox", "kopia-mirror"]
sync_every = "6h"

[volumes.media]
path       = "/volume1/media"
sync_to    = ["cloudbox", "htpc"]
sync_every = "24h"

[destinations.cloudbox]
type             = "sftp"
host             = "u123456.your-storagebox.example"
user             = "u123456"
password         = { env = "CLOUDBOX_PASSWORD" }
root             = "/squirrel"
known_hosts_file = "/volume1/squirrel/known_hosts"
layout           = "packed"
encrypted        = true               # key.txt beside this config

[destinations.kopia-mirror]
type     = "kopia"
root     = "/volume2/kopia-repo"      # second disk group: independent format
password = { env = "KOPIA_REPO_PASSWORD" }

[nodes.htpc]
endpoint = "https://htpc.home:8443"
[nodes.htpc.auth]
bearer = { env = "SQUIRREL_PEER_HTPC" }
[nodes.htpc.tls]
cert_fingerprint = "sha256:…"
```

### laptop — roaming edge

```toml
db        = "~/.squirrel/index.db"
node_name = "laptop"

[agent]
# No `listen`: this roaming laptop never receives peer syncs, so the agent
# runs the sync/index schedulers *without* an HTTP listener (F35). With no
# listener there is nothing to authenticate, so no [agent.auth] token either.

[volumes.photos]
path                     = "~/Pictures"
sync_to                  = ["nas"]
sync_every               = "1h"
offload_requires         = ["nas", "cloudbox"]
offload_max_evidence_age = "720h"

[volumes.docs]
path       = "~/Documents"
sync_to    = ["nas"]
sync_every = "1h"

[nodes.nas]
endpoint = "https://nas.home:8443"
[nodes.nas.auth]
bearer = { env = "SQUIRREL_PEER_LAPTOP" }
[nodes.nas.tls]
cert_fingerprint = "sha256:…"
```

### homepc — edge with a USB mirror

As laptop (`node_name = "homepc"`, same two volumes → nas, hourly),
plus:

```toml
[volumes.docs]
path    = "~/Documents"
sync_to = ["nas", "usb"]

[destinations.usb]
type = "local"
root = "/media/usb-backup"            # .squirrel-volume marker guards this
```

### htpc — receive-only edge

```toml
db        = "/var/lib/squirrel/index.db"
node_name = "htpc"

[agent]
listen = "0.0.0.0:8443"               # receives nas's pushes
[agent.tls]
cert = "/var/lib/squirrel/agent.crt"
key  = "/var/lib/squirrel/agent.key"
[agent.auth]
token = { env = "SQUIRREL_AGENT_TOKEN" }
[agent.auth.peers.nas]
bearer = { env = "SQUIRREL_PEER_NAS" }

[volumes.media]
path                     = "/data/media"
offload_requires         = ["cloudbox"]
offload_max_evidence_age = "720h"

[volumes.photos]
path = "/data/photos"

[nodes.nas]                            # not in any sync_to: exists so the
endpoint              = "https://nas.home:8443"  # htpc can *pull durability*
pull_durability_every = "24h"          # from nas on its own clock (F33), so the
                                       # media offload gate's relayed
                                       # cloudbox evidence stays fresh with
                                       # zero typed commands
[nodes.nas.auth]
bearer = { env = "SQUIRREL_PEER_HTPC" }
[nodes.nas.tls]
cert_fingerprint = "sha256:…"
```

## Steady state: what runs untyped

Per [ux-principles](ux-principles.md#1-set-up-once-then-trust), after
bootstrap the household should run itself. Today's coverage:

| Loop | Automated today? |
|---|---|
| Index + sync on cadence (`sync_every`/`index_every`) | ✅ agent scheduler |
| Drift detection (`scan_interval`) | ✅ agent, hub |
| Index snapshots local + ride-along | ✅ on every successful sync |
| Durability pull after node sync | ✅ initiator side only |
| Offsite fingerprint re-check (`verify_every`) | ✅ agent, per-destination or an `[agent]` default (F32) |
| Durability refresh on a *receive-only* node (htpc) | ✅ agent, per-node `pull_durability_every` (F33) |
| Applying a config edit | ✅ agent reloads it in place; an edit to the listener, credentials or scan loop latches the restart it still needs ([F9](friction-log.md)) |
| Offload | ❌ manual by design; readiness shows on `status` and the TUI ([F17](friction-log.md)) |
| Checking the recovery kit | ❌ only a human can; the hub's `status` and TUI ask every 30 days |

## Lifecycle checkpoints

The moments the testbed walk has to cover, in rough story order:

1. **Bootstrap day** — five configs written by hand; tokens generated
   and distributed; TLS certs created and fingerprints pinned;
   `squirrel key new` on the nas and the recovery kit into the password
   manager; `sync --init` per fresh destination. How many steps, how many chances
   to get one silently wrong?
2. **First full push** — terabytes to the offsite over home upload
   bandwidth: interruptions, resume, progress visibility over days.
3. **Steady state** — a week of untyped operation; does the TUI answer
   "am I safe?" on each machine ([principle 3](ux-principles.md#3-the-tui-must-answer-am-i-safe-in-one-glance))?
4. **Return from a trip** — laptop reappears after three weeks with
   2 000 new photos; catch-up sync, evidence staleness
   (`offload_max_evidence_age`) recovery.
5. **Offload day** — laptop is full; old photo years go. Gate refusals
   must be legible; the relayed-evidence path must be visible, not
   mystical.
6. **Conflict** — the same document edited on laptop and homepc between
   syncs; `.squirrel-conflicts/` must be discoverable and resolvable.
7. **Scary moments** — a verify mismatch on cloudbox; cloudbox dark
   for a month (evidence ages out, offloads freeze — correctly, but
   how does the operator find out *why*?); the USB disk left unplugged
   (marker refusal).
8. **Restore day** — the laptop dies; new laptop, restore docs + photos
   from nas. Separately: the nas dies; a replacement with the config, the
   login, the host key line, the secrets and the recovery kit brings back
   every volume *and the index* with `squirrel recover --from cloudbox`.

## Deliberate scope cuts

- **s3, b2, gcs** — refused until squirrel has its own cloud transport.
- **NAS vendor packaging** — container setup is below squirrel; we
  assume "can run a Docker container".
- **Desktop app** — explicitly later; nothing here may depend on it.

## Open questions

Friction and open questions are tracked exclusively in
[`friction-log.md`](friction-log.md) — the items formerly listed here
became F1, F3, F4, F34, and F35.
