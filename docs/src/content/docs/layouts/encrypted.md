---
title: Encryption
description: Encrypt a local or sftp destination with a key that stays on the machine that pushes, and get files back with squirrel or without it.
---

A `local` or `sftp` destination with `format = "encrypted"` holds nothing that
can be read without your key:

```toml
[destinations.cloudbox]
type   = "sftp"
host   = "cloudbox.example"
user   = "backup"
root   = "/srv/squirrel"
format = "encrypted"
```

Every file squirrel writes there is an [age](https://c2sp.org/age) file,
encrypted to a post-quantum key: file contents, packs, manifests, placement maps,
[index snapshots](/squirrel/configuration/index-snapshots/) and markers. File and
volume names are keyed hashes, which show neither a path nor a content hash. The
destination holds no key. It stores the files as
[packs and objects](/squirrel/layouts/packed/).

Every `local` and `sftp` destination names its `format`. The other one is a
[mirror](/squirrel/layouts/mirror/), whose files are readable. On `kopia`
`format` is refused, because kopia encrypts its repository itself.

## What the destination still shows

How many volumes and files there are, when each file landed, the run numbers, and
the size of each pack, manifest and map. An object, which is one file stored on
its own, is padded, so its size only hints at the file's size. A pack is not: a
push of one new small photo makes a pack that shows about how large it is.

## Setting up

1. Run [`squirrel key new`](/squirrel/reference/cli/#squirrel-key). It writes the
   key file `key.txt` beside the config file, after you have saved a copy of it,
   the **recovery kit**, in your password manager and pasted it back.
2. Declare the destination with `format = "encrypted"`, on an empty root: on a disk
   that already holds files, system files included, use a new folder on it.
3. Run `squirrel index <volume>`, then
   `squirrel sync <volume> --to <destination> --init`.

The key file has to lie outside every volume, or the volume would copy it to its
destinations. Every push looks first and refuses a volume that holds it, or an
exact copy of it under any name. A copy that differs in any byte goes unnoticed,
so keep the kit in your password manager and in no synced folder.

A root holds one format. Squirrel refuses a root that holds a mirror's files for
an encrypted destination, and an encrypted root for a mirror. It also refuses a
root that holds packed files that aren't encrypted, which it
[no longer reads](/squirrel/guides/upgrading/). To encrypt what a mirror holds,
declare a new destination under a new name, with a new root, and sync to it.
Restore offloaded files, removed here to free up space, before you remove the old
destination: only it holds them. Do not change the old one in place, and do not
reset it.

## The key file and the kit

:::danger
Without the key file and without the kit, nothing on an encrypted destination can
ever be opened. There is no other way in.
:::

A new machine needs more than the kit to reach the destination: see
[what to keep in your password manager](/squirrel/start/quickstart/#what-to-keep-in-your-password-manager).

`squirrel key new` on a machine that has a key file adds a key. New files are
encrypted to the new key, and the old keys stay in the file to open older ones,
so store the new kit in your password manager as a new entry, and keep the
entries you have: an old kit may hold the only copy of a key. Nothing is
uploaded again. Whoever
holds an old key and can read the destination still opens every file written
before the new one, and can test whether a known file is stored there.

## How safe is a push

A push decrypts what it sends while it sends it, so a file that doesn't open
never gets its name. The fingerprint squirrel records is the hash of the stored,
encrypted bytes. A local disk reads each file back; an sftp server hashes it with
its own command. [`squirrel verify`](/squirrel/guides/verification/) compares the
same stored bytes, and checks that `key.txt` holds the keys each file needs,
which squirrel records as it stores the file. When one is missing, the pass
names it and raises the alarm, also when the root doesn't open without it. Copy
the key into `key.txt` from a kit that holds it, and run `squirrel verify` again.
If no kit holds it, declare a new destination under a new name with a new, empty
root, sync to it with `--init`, and restore offloaded files before you remove the
old one.
[Offload](/squirrel/guides/offloading/) frees a file only while its keys are in
`key.txt` and in the last kit check.

An sftp server without a hash command proves only that a file is there with the
right size. That never counts for [offload](/squirrel/guides/offloading/), which
frees no space on its strength.

A file that is at its name already, such as one a push sent right before it died,
is downloaded and has to decrypt to the expected content. Squirrel never replaces
it.

## When squirrel refuses

| What it says | What happened | What to do |
|---|---|---|
| there is no key file | A new or rebuilt machine. | Save your kit as `key.txt` beside the config file, readable only by you. |
| the key file lies in a volume | The `key.txt` beside the config holds a key, and a push of that volume would copy it. | Move the config and the key file out of every volume and name the config with `--config` or `SQUIRREL_CONFIG`; if the key file is a link, move the file it points to. If the volume was synced meanwhile, delete those copies, make a new key and start a new root. |
| a file in a volume is a copy of the key file | A kit was saved, or the config folder copied, into a synced folder. | Delete that copy or move it out, then run `squirrel index <volume>`. If the volume was synced meanwhile, delete those copies at the destinations, make a new key and start a new root. |
| no key in `key.txt` opens `.squirrel-naming` | The key file belongs to another destination or lacks a key, which `squirrel status` then names, or that file in the root is damaged. | Put the right key file in place. When it is the right one, restore, recover and verify still work; to push again, move `.squirrel-naming` away, keeping it, and run `squirrel sync <volume> --to <destination> --init`. |
| the key file does not hold the key this index snapshot was written with | `recover` with a kit saved before the newest key was added, or a damaged snapshot. | Use the newest kit. Without one, install an older snapshot the message names, with `--snapshot`; files written with the newest key stay closed, and `recover` says so when it ends. With the newer key at hand, run `recover` again before you sync. |
| `.squirrel-naming` could not be read | That file in the root can't be read, or the destination stopped answering. | Restore, recover and verify still work. If the file is damaged, move it away, keeping it, and sync with `--init`. |
| no volume marker opens either | The key file is the wrong one, or `.squirrel-naming` and the volume markers are all damaged. | With the right key file in place, move `.squirrel-naming` away, keeping it, and run the command again. |
| `.squirrel-volume`: if the file is damaged, move it away | A volume's marker in the root can't be read or opened. | Move that file away, keeping it, and sync with `--init`, which writes it again. |
| the first key in `key.txt` is not the one that named the files | The first key names every file, and the key file has another one at its top. | When the message names a line of the file, move that line above the other keys. Otherwise put the key file of this root back, from your kit. |
| the root holds files and no `.squirrel-naming` | Something removed the file. | Restore, recover and verify still work. `--init` on a volume that was pushed there writes it back. |
| the last successful sync left no pack placement map | The map is missing: the root was wiped or damaged, or is another one. | Put the right root or the map back and sync again. Otherwise `squirrel destination reset <destination> --yes`, which names the offloaded files to restore first, with the commands; then sync each volume with `--init`. |
| the root lacks files squirrel records uploading there | A file under the root was deleted or cut short, or the config points at another root. | Put the right root or the missing files back, then run `squirrel verify <destination>`. Otherwise `squirrel destination reset <destination> --yes`, which names the offloaded files to restore first, with the commands; then move away a file the message names, keeping it, and sync each volume with `--init`. |
| the name carries the run number | The index is older than the destination, as after copying an old index file back by hand, or two machines count their runs in one root. | Run the sync again, until a number is free. |

## Getting files back

`squirrel restore` works as for any destination. When the machine is lost,
restore the config file on a new one, save the kit as `key.txt` beside it, and
run `squirrel recover --from <destination> --execute`. See
[Recovery](/squirrel/guides/recovery/).

## Getting files back without squirrel

You need the kit, the destination's files, [age](https://age-encryption.org) 1.3
or newer, `sqlite3`, `zstd`, `tar` and Python with the
[`blake3`](https://pypi.org/project/blake3/) package:

```sh
umask 077
python3 -m venv blake3-env
. blake3-env/bin/activate
pip install blake3
```

Save the kit as `key.txt` in the folder you work in. Squirrel accepts white space
around a line of the key file and `age` refuses it, so remove it, as a saved kit
may carry some:

```sh
sed 's/^[[:space:]]*//; s/[[:space:]]*$//' key.txt > key.clean && mv key.clean key.txt
```

Save this as `names.py`. It computes the names squirrel gave the files, from the
first key in `key.txt`:

```python
import sys

import blake3


def naming_key():
    with open("key.txt") as keys:
        first = next(l.strip() for l in keys if l.startswith("AGE-SECRET-KEY-PQ-1"))
    context = "squirrel destination artifact naming v2"
    return blake3.blake3(first.encode(), derive_key_context=context).digest()


kind, value = sys.argv[1], sys.argv[2]
if kind == "hash":
    with open(value, "rb") as file:
        print(blake3.blake3(file.read()).hexdigest())
else:
    data = value.encode() if kind == "volume" else bytes.fromhex(value)
    message = kind.encode() + b"\0" + data
    print(blake3.blake3(message, key=naming_key()).hexdigest())
```

On an sftp destination, download the root, or the files each step names, with any
SFTP client, for example `sftp -r backup@cloudbox.example:/srv/squirrel copy`.
Then set these three to your own: where the files are, the volume's name and the
destination's name in the config.

```sh
root=copy
volume=pictures
destination=cloudbox
```

**1. Open the newest index snapshot.** It is the one whose name sorts last:

```sh
dir=$(python3 names.py volume "$volume")
snapshot=$(ls "$root/$dir/.squirrel-index" | tail -n 1)
age -d -i key.txt "$root/$dir/.squirrel-index/$snapshot" > index.db
```

**2. List the volume's files.** Each line is a path, its size, its BLAKE3 and its
pack key, which is empty for a file stored on its own:

```sh
sqlite3 index.db "
  SELECT CASE d.path WHEN '' THEN f.name ELSE d.path || '/' || f.name END,
         c.size_bytes, lower(hex(c.blake3)),
         (SELECT lower(hex(p.pack_key)) FROM pack_members m
            JOIN packs p ON p.id = m.pack_id
            JOIN remote_packs r ON r.pack_id = p.id
           WHERE m.content_id = c.id AND r.destination = '$destination' LIMIT 1)
    FROM files f
    JOIN folders d ON d.id = f.folder_id
    JOIN volumes v ON v.id = d.volume_id
    JOIN contents c ON c.id = f.content_id
   WHERE v.name = '$volume' AND f.status IN ('present', 'offloaded')"
```

**3. Get one file.** Copy its three values from the line:

```sh
size=123
hash=26e7…e5ad
pack=9f3a…1c02
```

A file stored on its own ends in zeros, which `head` cuts off. An empty file
needs no download.

```sh
name=$(python3 names.py object "$hash")
age -d -i key.txt "$root/objects/$name" | head -c "$size" > recovered
```

A file in a pack:

```sh
name=$(python3 names.py pack "$pack")
age -d -i key.txt "$root/packs/$name" | zstd -d | tar -xOf - "$hash" > recovered
```

**4. Check it.** This has to print the file's BLAKE3:

```sh
python3 names.py hash recovered
```

**If no snapshot opens,** decrypt the manifest segments and the placement maps in
run order, and [replay them](/squirrel/reference/formats/#replaying-segments) for
each path's BLAKE3, size and pack key:

```sh
for run in $(ls "$root/$dir/index" | sort -t - -k 2 -n); do
  age -d -i key.txt "$root/$dir/index/$run"
done
for map in $(ls "$root/packs" | grep '^map-' | sort -t - -k 2 -n); do
  age -d -i key.txt "$root/packs/$map"
done
```

## Kopia

A [kopia destination](/squirrel/layouts/kopia/) is an encrypted repository on a
local path, protected by the password you give it. Keep that password safe:
without it the repository can't be read.
