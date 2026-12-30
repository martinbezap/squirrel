---
title: How Squirrel works
description: One page about all of Squirrel — the life of a file, then every operation, interface, destination, background job, setting and safety rule, with what depends on what.
---

This page explains all of Squirrel in one place. The first half follows a photo
through its life. The second half lists every part there is, what it is for and
what needs it. Each part links to the page with the details.

## The words

| Word | Meaning |
|---|---|
| **Volume** | A folder you want to keep safe, with a name, such as `pictures`. |
| **Index** | Squirrel's own database on this machine. It records which files there are, what is in them and where their copies are. |
| **Destination** | A place that holds copies and runs no Squirrel: a disk or an SFTP server. |
| **Node** | Another machine that runs Squirrel itself. |
| **Agent** | The Squirrel process that runs in the background and does the routine work. |
| **Run** | One operation, such as a sync. Every run is recorded and stays recorded. |

## The life of a photo

### 1. Squirrel gets to know it

```
cat.jpg
   │  read once
   ▼
fingerprint 26e7…
   │  written to
   ▼
index: "26e7… is at cat.jpg"
```

`squirrel index` reads every file of a volume and computes a fingerprint of its
content, a BLAKE3 hash. The fingerprint is the file's identity. The path is only
where it was seen.

So Squirrel notices that a renamed photo is the same photo, and that an edited
one is new. The index keeps the old entry when a file changes or disappears.
More: [the core principle](/squirrel/start/principle/).

### 2. It is copied

```
           ┌─▶ USB disk
Pictures ──┼─▶ SFTP server
           └─▶ another machine
```

`squirrel sync` sends what is new to every place the volume names in `sync_to`.
It hashes each file while it sends it, and then checks what arrived as well as
that place allows.

A sync never deletes. When you change a photo, the old version stays at the
destination. When you delete a photo, its copy stays too. More:
[syncing](/squirrel/guides/syncing/).

### 3. The copies are checked again

Disks rot and servers lose files. `squirrel verify` looks at the stored copies
again, long after they were written. It also asks other machines whether they still
hold the files that you offloaded because they had them. If one is gone or changed, it raises an
alarm that stays until you deal with it. More:
[verification](/squirrel/guides/verification/).

### 4. You ask "am I safe?"

`squirrel status` answers with green, amber or red for each volume and each
place. The terminal interface shows the same. Anything that isn't green says what
to do.

### 5. The laptop is full

```
USB disk:  "I have it"  ─┐
                         ├─▶ delete
server:    "I have it"  ─┘   cat.jpg
                             here
```

`squirrel offload` deletes the local file to free space, but only when every
place you name in `offload_requires` has proven that it holds the content. The index remembers the
file, and `squirrel restore` brings it back. Such a file is called **offloaded**.
More:
[offloading](/squirrel/guides/offloading/).

### 6. Something goes wrong

| What happened | What helps |
|---|---|
| Files are gone or damaged on this machine | `squirrel restore` brings back the volume, or only some files, from a destination or another machine |
| The whole machine is gone | `squirrel recover` installs the index from a destination, then restores the volumes |
| A machine is gone, and another node has its files | `squirrel restore --from <node>` on the new machine fetches them |
| A copy at a destination is damaged | `squirrel verify` says which one and how to repair it |
| The same file was edited on two machines | Both versions stay, and `squirrel conflicts` lists the file |
| An offloaded file has no copy left | `squirrel tombstone` lists it, and lets you accept the loss |
| Squirrel itself is gone | The stored files can be [read with standard tools](/squirrel/reference/formats/#disaster-recovery-without-squirrel) |

The agent does steps 1 to 3 by itself once you give it a
[schedule](#everything-the-agent-does). Step 5 never happens by itself, and neither
does anything in step 6.

---

## Every operation

These are all the commands. Every flag is in the
[CLI reference](/squirrel/reference/cli/). The [agent](/squirrel/guides/agent/)
can do some of them on a schedule.

### Keep files safe

**`index <volume>`** reads the volume and updates the index. *The agent can do it.*

- `--shallow` trusts a file's size and time instead of reading it.
- `--dry-run` only reports.
- `--workers` sets how many files are read at once, and `--progress` shows how far
  it is.

**`sync [<volume>]`** sends new content to the volume's destinations and nodes.
*The agent can do it, but never with `--init`.*

- Started by hand, it sends what the index already knows, so run `index` first. The
  agent does both.
- `--to` picks one place.
- `--init` allows the first use of a new destination.
- `--dry-run` only reports, except with Kopia, which refuses it.
- `--progress` shows how far it is.

**`verify [<destination or node>]`** checks the copies at a destination again, or
asks a node for the files that were offloaded because it had them. *The agent can do
it.*

**`audit [<volume>]`** does the same as `index`, but is recorded as an audit. *The
agent can do it.*

- Without a flag it trusts size and time.
- `--deep` reads every file.
- `--folders` checks only the index against itself. The agent never does this one.

Neither `index` nor `audit` can tell damage from an edit. A file with different
content counts as a new version, and the old one stays at the destinations.

### Free up space

**`offload <volume> [path…]`** deletes local files that every required place has
proven to hold. It needs a path or an age, and `.` means the whole volume. *Only you
can start it.*

- `--older-than 90d` picks files by age.
- `--dry-run` only reports, and `--per-file` lists each refused file.
- `--dangerously-trust-last-sync` skips the last look at the required places.

### Get files back

**`restore <volume> [path…]`** brings back a whole volume, or only the files and
folders you name, from a destination or another node. *Only you can start it.*

- `--from` picks the destination or node.
- `--to` restores into another folder and replaces no file there.
- `--in-place` allows the volume's own folder when it has files in it. Replaced files
  are kept.
- `--dry-run` only reports.

**`recover --from <destination>`** rebuilds a lost machine: the index first, then
the volumes. *Only you can start it.*

- It only reports what it would do, until you add `--execute`.
- `--snapshot` picks an older copy of the index.
- `--yes` answers every question with yes, and `--force` installs an index that
  forgets offloaded files.
- It refuses while another Squirrel process has the index open, so stop the agent
  first.

### Ask questions

| Command | What it answers |
|---|---|
| `status [<volume>]` | Is everything safe? The exit code says it too: 0 green, 1 amber, 2 red |
| `query <path or hash>` | What does Squirrel know about this file? `--history` adds its earlier versions |
| `query --duplicates` | Which content is stored at more than one path? |
| `query --missing` | Which files were there once and are gone? |
| `query --from <node>` | Which files first appeared on that machine? |
| `runs` | What did Squirrel do, and from which backup was the index restored? `--failed`, `--changes`, `--volume`, `--limit` narrow it down |
| `tombstone <volume>` | Which offloaded files have no proven copy? |
| `hooks` | What did the [hooks](#hooks) do? `--volume` and `--limit` narrow it down |
| `volumes` | Which volumes does the index know? |
| `conflicts` | Which files were edited on two machines at once? |
| `peer-sync history` | How far had each sync with a node come, and when? |
| `config check` | Is the config file valid, and do its folders exist? |
| `version` | Which build is this? |

### Clear something up

| Command | When you need it |
|---|---|
| `verify clear-alarm <destination or node>` | You have seen an alarm, and don't need the lost copy there |
| `tombstone <volume> <path…>` | You accept that an offloaded file is gone forever. This also ends an alarm that is only about such files |
| `conflicts resolve <volume> <path>` | You have dealt with a file that was edited twice |
| `runs fail <id>` | A run was killed and still counts as running |
| `destination reset <destination>` | A destination was wiped or replaced, and Squirrel should forget what it recorded there. `--dry-run` previews it, `--yes` does it, and `--forget-offloaded` gives up files that may be only there |

### Set up and maintain

| Command | When you need it |
|---|---|
| `key new`, `key check` | Make the encryption key, and check that your saved copy still matches. `status` reminds you of the check after 30 days |
| `agent` | Run the background process |
| `agent cert` | Make the certificate for an agent that other machines connect to. `--force` replaces one |
| `node pair` | Print the matching settings for two machines, for you to paste. Three flags fill in the addresses and the certificate |
| `peer-sync pull-durability` | Ask a node what its destinations hold, for `status`. `--allow-rewind` accepts an older answer |
| `db backup`, `db check`, `db restore`, `db schema` | Copy, test, replace or describe the index by hand. `--to` and `--keep` say where a copy goes and how many stay. `db restore` refuses while another process has the index open, and `--force` accepts a copy that forgets offloaded files |
| `tui` | Open the terminal interface |
| `completion` | Print the completion script for your shell |

## Every interface

| Interface | What you can do there | What it needs |
|---|---|---|
| **Command line**, `squirrel` | Everything | — |
| **Terminal interface**, `squirrel tui` | Look: the dashboard, runs, volumes and their folders, hooks. It starts nothing | — |
| **Desktop app**, `squirrel-desktop` | Browse volumes, look up files, list duplicates and missing files, see runs, and start `index` and `sync`. It shows no `status`, has no `offload`, `verify` or `restore`, and can't do the first sync to a new destination. Its syncs save no [copy of the index](#everything-the-agent-does) | A build from source |
| **Menu bar**, `squirrel-desktop --menubar` | A small panel with the volumes and the running work, on macOS | The desktop app |
| **Browser**, `squirrel-desktop --serve <address>` | The desktop app as a web page. It has no login | The desktop app |
| **Agent's web interface** | `GET /v1/health` for monitoring. The rest is for other nodes | `listen` in `[agent]` |

The command line and the terminal interface are built for Linux, macOS and Windows.

## Every place a copy can go

There are four kinds of place. A `local` disk and an SFTP server each have a
layout: a **mirror** looks like your folder, a **packed** destination stores each
content once and bundles small files.

| | Mirror on a disk | Mirror on SFTP | Packed on a disk | Packed on SFTP | Kopia repository | Another node |
|---|---|---|---|---|---|---|
| Your files are visible as normal files | yes | yes | no | no | no | yes |
| Same content stored once | no | no | yes | yes | yes | no |
| Can be encrypted by Squirrel | no | no | yes | yes | no, Kopia does it | no |
| Old versions stay | yes | yes | yes | yes | until Kopia deletes them | yes |
| How a new copy is checked | read back in full | hashed by the server | read back in full | hashed by the server | Kopia reads a sample | hashed on both sides |
| `verify` can check it later | size and time, and a tenth of the content each time | size and time, and the content: hashed by the server, or a tenth read back | yes | yes | no | yes, for offloaded files |
| Can prove a file for `offload` | yes | yes | yes | yes | no | yes |
| `restore` works from it | yes | yes | yes | yes | no, use Kopia | yes |
| `recover` works from it | yes | yes | yes | yes | no | no |
| Needs another program | no | no | no | a hash command on the server | `kopia` | Squirrel's agent there |

Without a hash command on the server, a packed SFTP destination still stores
everything, but it proves nothing for `offload`, and `verify` only sees whether
files are there. A mirror on such a server still proves its files: `verify`
downloads them and reads them back.

Cloud storage (`s3`, `b2`, `gcs`) is refused until Squirrel has its own transport
for it.

### Mirror

A folder tree like your own. Replaced files move to `.squirrel-history/`. You can
use the copy without Squirrel. It is the default. Choose it for a disk you want to
open and browse. More: [mirror](/squirrel/layouts/mirror/).

### Packed

Large files are stored one by one under their fingerprint, small files bundled
and compressed. A renamed file isn't sent again. Choose it for a server, for many
small files, and wherever you want encryption. Three settings tune it:
`pack_threshold`, `pack_size` and `zstd_level`. More:
[packed](/squirrel/layouts/packed/).

### Encryption

An option of the packed layout. Contents, names and the index are encrypted before
they leave this machine, with a key that is made to withstand quantum computers.
The destination sees only how many files there are, roughly how large they are and
when they arrived. The key is in `key.txt`, and you keep a copy of it, the
**recovery kit**, in your password manager. If you lose both, nothing can be opened.
More: [encryption](/squirrel/layouts/encrypted/).

### Kopia

Squirrel starts the separate program [Kopia](https://kopia.io), which keeps its
own encrypted repository on a local path. Its use is independence: a bug in
Squirrel can't damage a copy that another program made. Kopia deletes old
snapshots by its own rules, so Squirrel never frees a file because of it. More:
[Kopia](/squirrel/layouts/kopia/).

### Another node

Two machines with Squirrel exchange files directly over HTTPS, or over HTTP if
you set up no certificate. Usually one machine
is the hub: the others send their files to it, and it sends them on to the
destinations. More: [peer sync](/squirrel/guides/peer-sync/).

This is the largest part of Squirrel, because it brings its own tasks:

- each machine has a name, a token and usually a certificate, which `node pair`
  and `agent cert` create;
- the receiving machine runs an agent that listens;
- two machines can send different versions of a file to the same hub, or somebody
  edits it on the hub. Both versions stay, and the file is frozen until
  `conflicts resolve`;
- the nodes tell each other what their destinations hold, so that `status` on the
  laptop shows the hub's copies too;
- `offload` asks the other machine right before it deletes, and `verify` asks it
  again later.

**A volume goes in one direction only.** Once files have crossed from one machine to
another, a sync of that volume the other way fails. So a hub collects the changes of
several machines, but doesn't pass them back to the machines that sent files. A
deleted file isn't deleted on the other machine either. To set one up, see
[Set up a hub and a laptop](/squirrel/start/hub-and-laptop/).

## Everything the agent does

`squirrel agent` runs these jobs. Each has its own setting, and most are off until
you set it.

| Job | Setting | Default |
|---|---|---|
| Index a volume, then sync it | `sync_every` | off |
| Index a volume between syncs | `index_every` | off |
| Audit every volume | `scan_interval`, `scan_strategy` | off |
| Verify a destination or node | `verify_every` | weekly for those that `offload` relies on, otherwise off |
| Ask a node what its destinations hold | `pull_durability_every` | after each sync to that node, otherwise off |
| Run your command | [`hook`](#hooks) | off |
| Receive files from other nodes | `listen` | off |
| Apply changes of the config file | — | always, within a minute. A few settings of the agent itself need a restart |
| Close runs that were killed | — | always, at its start |

The agent's indexing trusts size and time. Only `scan_strategy = "deep"` reads
every local file again on a schedule.

After every successful sync by the agent or the command line, Squirrel also copies
its index into a folder beside it, and to the destination if that is a disk or an
SFTP server. `recover` needs the copy at the destination. An unencrypted
destination then holds the file names of all your volumes. Before an update changes
the index, Squirrel keeps a copy too.
More: [index snapshots](/squirrel/configuration/index-snapshots/).

### Hooks

A volume can name a command that the agent runs after each index run, on a
schedule, or both. Squirrel records whether it succeeded, and nothing else. It is
the way to start a tool that Squirrel doesn't know. More:
[hooks](/squirrel/guides/hooks/).

## Every setting

All settings are in one TOML file. Unknown ones are refused. Every value is in the
[configuration reference](/squirrel/reference/configuration/).

| Group | Settings |
|---|---|
| This machine | `db`, `node_name` |
| A volume | `path`, `sync_to`, `sync_every`, `index_every`, `offload_requires`, `offload_max_evidence_age` |
| A volume's hook | `command`, `timeout`, `interval` |
| Any destination | `type`, `root` |
| A disk or SFTP server | `layout`, `encrypted`, `concurrency`, `verify_every`, `verify_warn_after` |
| SFTP login | `host`, `port`, `user`, `password`, `key_file`, `known_hosts_file`, `host_key_algorithms` |
| Packed layout | `pack_threshold`, `pack_size`, `zstd_level`, and on SFTP `hash_algo` (`md5`, `sha1`, `sha256` or `blake3`) |
| Kopia | `password`, `verify_files_percent` |
| Copies of the index | `enabled`, `dir`, `keep`, `cloud`, `cloud_keep` |
| The agent | `listen`, `db`, `tls.cert`, `tls.key`, `auth.token`, `auth.peers`, `scan_interval`, `scan_strategy`, `verify_every`, `verify_warn_after` |
| Another node | `endpoint`, `auth.bearer`, `tls.cert_fingerprint`, `dedup_strategy`, `pull_durability_every` |

Passwords and tokens can come from environment variables. `--config` or
`SQUIRREL_CONFIG` names another config file, and `--db` another index. Without a
password or key file, an SFTP login uses your running `ssh-agent`.

## The rules that always hold

No setting turns these off.

- **A sync never deletes.** Only `offload` deletes your files, and only by hand.
  Kopia is the exception, since it keeps its own rules.
- **Old versions stay.** A replaced file moves to `.squirrel-history/` on a
  mirror and stays in place in a packed destination. A restore moves what it
  replaces to `.squirrel-restore-history/`. Conflicts are in
  `.squirrel-conflicts/`.
- **A new destination needs your word.** The first sync to it takes `--init`, so an
  unplugged disk is never mistaken for an empty one. The marker file
  `.squirrel-volume` tells them apart. A node has no such step: it accepts every
  volume that its own config names.
- **Only this machine's own proof frees a file**, and `offload` looks at each
  required place right before it deletes. `--dangerously-trust-last-sync` skips
  that look for one run.
- **SFTP servers must be known.** A server whose key isn't in `known_hosts` is
  refused.
- **Alarms stay** until a clean check, or until you end them with
  `verify clear-alarm` or `tombstone`.
- **Runs are never deleted.**

## What Squirrel leaves out

- **No expiry.** Nothing removes old versions, so destinations only grow.
- **No filter.** A volume is copied whole. No setting leaves out a file or folder.
- **No two-way sync.** A volume goes from one machine to another, never back.
- **No restore to a date.** Old versions are kept, but `restore` brings back the
  newest one. `recover --snapshot` can go back to an older index.
- **Content, path and time only.** Symbolic links are skipped, and permissions,
  owners and empty folders aren't recorded.

Kopia reads the folder by itself, so the filter and the last point don't apply to
its copies.

## What depends on what

Everything needs the index, and nothing needs the terminal interface or the desktop
app. For the rest, this table shows which parts go together, and what you
lose without them.

| Part | Needs | Is needed by | Without it |
|---|---|---|---|
| Mirror | index | — | no copy you can open like a normal folder |
| Packed | index | encryption, `offload` with an SFTP server | no encryption, and every small file is sent on its own |
| Encryption | packed, `key` | — | whoever runs the server can read your files |
| Kopia | the `kopia` program | — | no copy made by a second program |
| Nodes | an agent that listens, `node pair`, `agent cert`, `conflicts` | a hub that receives from other machines | each machine sends to the destinations itself |
| `verify` | a mirror, a packed destination or a node | regular proof for `offload` | damage shows only at a restore |
| `offload` | a place that can prove files, `restore`, `verify`, `tombstone` | — | files stay on this machine until you delete them yourself |
| `restore` | a mirror, a packed destination or a node | `offload`, `recover` | you copy files back by hand |
| `recover` | copies of the index at a destination, `restore` | — | after losing a machine, you rebuild with `db restore` and `restore` |
| `audit` | index | the agent's regular full read | you run `index`, which does the same |
| Hooks | the agent | — | you schedule the other tool yourself |
| Agent | — | nodes that receive, every schedule, hooks | you run each command yourself, or from a scheduler |

Next: the [quickstart](/squirrel/start/quickstart/), or
[set up a hub and a laptop](/squirrel/start/hub-and-laptop/).
