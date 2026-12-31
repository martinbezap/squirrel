# The reference setup

The canonical household squirrel is designed for. It is deliberately
expansive: five machines, three volumes, and every supported target
type in play — four peer nodes, `local` and `sftp`
destinations in both formats, mirrored and encrypted,
offload on a machine's own proof. If the UX works here, the two-machine starter setup falls out
for free.

This is the yardstick for feature design, not just for the current UX
push: when proposing any change, place it in this household first —
which machine runs it, what it looks like from the other seats, and
what happens to it at each lifecycle checkpoint below.

## Machines

| Machine | Role | Storage | Squirrel role |
|---|---|---|---|
| **nas** | Synology/QNAP, always on, runs squirrel in a container | 8 TB | **Hub node.** Master copy of everything; receives peer-syncs; the only machine that talks to the offsites; reads every file in full on a schedule |
| **laptop** | Daily driver, roaming, often asleep or away | 512 GB | Edge node. Originates photos and docs; pushes to nas; offloads old photo years to reclaim space |
| **homepc** | Desktop at home, regularly on | 2 TB | Edge node. Originates photos and docs; pushes to nas; also mirrors to a USB disk (`local` destination) |
| **htpc** | Home theater PC on the TV, no GUI, always at home | 1 TB | Edge node, receive-only. Holds the media + photos it plays back; nas pushes to it; offload frees nothing here |
| **cloudbox** | Rented storage box: **SFTP access and `sha256sum`, no other programs** (Hetzner-Storage-Box-like) | 5 TB | `sftp` **destination** only — no agent, no index. Packed and encrypted: the offsite copy |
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
key: they send nothing to an encrypted destination, and they restore from the
nas.

Whether the kit is still there only a human can tell, so once the last
`squirrel key check` is 30 days old, the nas's `status` and TUI ask for one.

## Topology

```
 laptop ──peer-sync──▶ ┌─────┐ ──native──▶ cloudbox  (sftp, packed, encrypted)
 homepc ──peer-sync──▶ │ nas │ ··········▶ s3archive (waits for the cloud transport)
                       │     │
 htpc  ◀──peer-sync──  └─────┘
   ▲                      │
   └───── what the offsites hold is reported to the edges ────┘

 homepc ──native──▶ usb (local mirror, .squirrel-volume marker)
```

`native` is squirrel's own transport ([native-mirror.md](native-mirror.md)):
every `local` and `sftp` destination, in either format.

Initiation direction follows availability: the intermittently-awake
machines (laptop, homepc) initiate toward the always-on nas; the nas
initiates toward the always-on htpc. A sleeping laptop can't be dialed,
so nothing ever tries.

## Volumes and flows

| Volume | Lives on | Flow | Offload |
|---|---|---|---|
| **photos** | laptop, homepc, htpc, nas (master) | laptop/homepc ⇄ nas → cloudbox; nas → htpc for TV slideshows | laptop offloads old years that it has sent to nas and nas still has |
| **docs** | laptop, homepc, nas (master) | laptop/homepc ⇄ nas → cloudbox; homepc also → usb | never — small enough to keep everywhere |
| **media** | nas (master), htpc | nas → htpc; nas → cloudbox | never — htpc is receive-only, so nothing it holds has proof of its own |

A sync to a machine first brings that machine's new files, edits and deletions,
then pushes. So laptop and homepc get each other's photos and docs through nas, and
nas takes a file that was saved on htpc. The laptop then holds the new photos of
both until it offloads them. docs is mutable, so a document deleted on the laptop goes
from homepc and nas, which keeps it in its history. photos and media are archives: a
photo deleted by hand on the laptop comes back. A file deleted by hand on nas or htpc
comes back too, because machines that receive syncs send no deletions of their own, and
nas or htpc says that it lost it. To delete there, `squirrel delete` is run on nas
([sync-both-ways.md](sync-both-ways.md)).

Until the cloud transport the household has one offsite, cloudbox.
s3archive joins these flows as the second one.

Offload gates may name only targets that *produce durability evidence*.
Three shapes do: an encrypted destination, content-verified once every object and
pack has a fingerprint; a mirror squirrel writes, content-verified once every
copy has one — on a local disk like usb, read back through BLAKE3 before the
commit, and over sftp, hashed by the server's `sha256sum` or read back by a
`verify` pass; and a peer node the offloading machine itself pushes to
(`peer-blake3`). Every destination can therefore be named in `offload_requires`
([F21](friction-log.md)).

A machine frees a file only on proof it recorded itself: its own pushes and
its own verify passes. The laptop therefore requires `nas`, the one target it
sends files to. A record is not enough to delete: right before a file goes,
offload looks at each required destination and asks each required machine, so a
disk has to be plugged in and a server reachable. A destination that keeps its
copies inside the folder itself frees nothing, on a disk and over sftp.
`--dangerously-trust-last-sync` skips that for one run, says which targets
nobody looked at, and can't be set in the config. The proof also has to be newer
than the file: one that arrives
from another machine while a push runs stays until the next push. What nas's
offsite holds reaches the laptop over the peer API and shows in
`squirrel status`, so the owner can see that a year is on
cloudbox before freeing it, and the report frees nothing. A report can be older
than the loss it should show, and a push of the hub covers only the files the
hub still has; content origin coordinates survive the hop, so the laptop's
photos stay attributed to `(laptop, run)` when nas forwards them.

The laptop's records say that it once sent a file to nas. Right before it
frees anything, `squirrel offload` asks nas which of the files it still has,
and nas reads each of them in full first, so a file deleted or damaged on nas
since then stays on the laptop. Away from a
connection to nas, the laptop frees nothing. `status` counts from the records
alone. What the laptop did free on the word of nas, its agent asks nas about
again every week with `squirrel verify nas`, and `status` turns red naming a file
that nas has lost.

A receive-only node (htpc) pushes nowhere, so it frees nothing by offload, and
it can have no `offload_requires` today. Its config declares neither cloudbox
nor nas, so if it names one anyway, `squirrel offload` stops and says so. Even
with a `[nodes.nas]` entry it would refuse every file with "this machine has
never pushed the volume to nas itself", whatever nas reported about it.
`squirrel status` stays amber until the name is out or the machine pushes there.
To free files there, give it a target of its own to push to.

## A copy made by another program

Every squirrel copy in the household — nas, htpc, cloudbox,
usb — is produced by the same walker, hasher, indexer, and upload
pipeline. A systematic squirrel bug (a walker silently skipping a
directory class, an indexer recording the wrong state) replicates
faithfully to all of them, and squirrel verifying itself cannot see it:
verification checks reality against squirrel's own beliefs. So the nas
also runs a backup program of the owner's choice, on a timer of its own,
into its second disk group. That copy is correct whether or not squirrel
is: a disjoint implementation walks the same disk. Squirrel neither
starts it nor knows about it, so it never shows on `status` and never
counts for offload; the timer has to say for itself when it fails.

The shared walker is literal: a mirror and a packed push both plan from the
index, so a file the indexer misses never reaches them. An independent walk of
the source is the other program's job alone, and it covers only photos and
docs. A periodic check comparing a plain directory walk with the index is the
candidate that would give every format some of that back (native-mirror.md,
decision 7).

Because its purpose is *implementation* redundancy, not geo redundancy
(cloudbox covers that), living on the nas's second
disk group is fine: independent, cheap, fast to restore from. It is
scoped to the irreplaceable volumes — photos and docs — and not to
media, which is large and replaceable.

The household keeps this copy **until squirrel is out of beta**, which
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
full_index_every = "720h"     # monthly read of every file: finds damage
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
mode       = "archive"
sync_to    = ["cloudbox", "htpc"]
sync_every = "6h"

[volumes.docs]
path       = "/volume1/docs"
mode       = "mutable"
sync_to    = ["cloudbox"]
sync_every = "6h"

[volumes.media]
path       = "/volume1/media"
mode       = "archive"
sync_to    = ["cloudbox", "htpc"]
sync_every = "24h"

[destinations.cloudbox]
type             = "sftp"
host             = "u123456.your-storagebox.example"
user             = "u123456"
password         = { env = "CLOUDBOX_PASSWORD" }
root             = "/squirrel"
known_hosts_file = "/volume1/squirrel/known_hosts"
format           = "encrypted"        # key.txt beside this config

[nodes.htpc]
endpoint = "https://htpc.home:8443"
[nodes.htpc.auth]
bearer = { env = "SQUIRREL_PEER_HTPC" }
[nodes.htpc.tls]
cert_fingerprint = "sha256:…"
```

Every machine with a token can list and read every folder of the nas, which is
what lets a laptop fetch its files back. When a laptop
is stolen, its token comes out of this config and the agent is restarted.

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
offload_requires         = ["nas"]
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
type   = "local"
format = "mirror"
root   = "/media/usb-backup"          # .squirrel-volume marker guards this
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
path        = "/data/media"
mode        = "archive"      # as on the nas
index_every = "24h"          # a folder no index run has read is amber

[volumes.photos]
path        = "/data/photos"
mode        = "archive"
index_every = "24h"
```

## Steady state: what runs untyped

Per [ux-principles](ux-principles.md#1-set-up-once-then-trust), after
bootstrap the household should run itself. Today's coverage:

| Loop | Automated today? |
|---|---|
| Index + sync on cadence (`sync_every`/`index_every`) | ✅ agent scheduler |
| Reading every file, to find damage (`full_index_every`) | ✅ agent, hub |
| Index snapshots local + ride-along | ✅ on every successful sync |
| Durability pull after node sync | ✅ initiator side only |
| Ending a peer push whose sender is gone | ✅ receiving agent: when that machine starts a new push, or after an hour without a call |
| Offsite fingerprint re-check (`verify_every`) | ✅ agent, per-destination or an `[agent]` default (F32), and weekly for a destination in `offload_requires` |
| Asking the hub about files offloaded on its word | ✅ agent, weekly for a machine in `offload_requires`, or on the `[agent] verify_every` default |
| Applying a config edit | ✅ agent reloads it in place; an edit to the listener, credentials or database latches the restart it still needs ([F9](friction-log.md)) |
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
   (`offload_max_evidence_age`) catching up.
5. **Offload day** — laptop is full; old photo years go. Gate refusals
   must be legible, and what the offsites hold must be visible before the
   owner frees anything.
6. **Conflict** — the same document edited on laptop and homepc between
   syncs; both versions must reach every machine side by side,
   named so that the owner sees which is whose.
7. **Scary moments** — a verify mismatch on cloudbox; cloudbox dark
   for a month (the nas's evidence ages — does anyone away from the nas
   find out?); the USB disk left unplugged (marker refusal).
8. **Restore day** — the laptop dies; new laptop under the old node name,
   `squirrel restore <folder> --from nas --in-place`, then `index` and `sync`.
   The same command brings offloaded files back to a living laptop. Separately:
   the nas dies; a replacement with the config, the login, the host key line,
   the secrets and the recovery kit brings back every volume *and the index*
   with `squirrel restore --whole-computer --from cloudbox`.

## Deliberate scope cuts

- **s3, b2, gcs** — refused until squirrel has its own cloud transport.
- **NAS vendor packaging** — container setup is below squirrel; we
  assume "can run a Docker container".

## Open questions

Friction and open questions are tracked exclusively in
[`friction-log.md`](friction-log.md) — the items formerly listed here
became F1, F3, F4, F34, and F35.
