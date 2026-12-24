# Native encryption: one key, the age format, and no rclone

*Proposed.* This is step 3 of replacing rclone with squirrel's own code, after
#210, #211 and [native-mirror.md](native-mirror.md) (#217). It deletes rclone
and encrypts packed destinations on `local` and `sftp` with squirrel's own code.

## Decisions

1. **The [age](https://c2sp.org/age) format:** an open file encryption format
   with a frozen specification, several implementations and a small tool.
2. **Hybrid post-quantum keys only** (`mlkem768x25519`, age v1.3 or newer):
   ML-KEM-768, which is built to resist a quantum computer, combined with the
   classic X25519. An attacker has to break both.
3. **One key.** It lives in a key file on the machine that pushes. A copy of
   that file in a password manager is the *recovery kit*. Every stored file is
   encrypted straight to that key, and the destination holds no key.
4. **A key is replaced by adding one,** without a new upload. The old key
   stays in the key file and keeps opening old files.
5. **Encryption only on the packed layout,** on `local` and `sftp`.
6. **Every sftp destination says whether it is encrypted.** s3, b2 and gcs
   destinations are refused until squirrel has its own cloud transport.
7. **rclone is deleted,** first, with the content-addressed layout, the
   `crypt` block and the code that only buckets used.
8. **The encryption layer sits at the transport,** so no write goes around it.
9. **The machine checks its own output while sending,** and verification runs
   on the encrypted bytes. `presence+size` never gates offload.
10. **Objects are padded,** always.
11. **Packs are not seekable.** The default pack size drops from 512 MiB to
    128 MiB, and a pack is recorded when it lands.
12. **A kit check is asked for every 30 days. Its age holds nothing back.** It
    has no setting, and no peer is told of it. What the last check lists does
    count: `offload` frees a file only when the keys it needs are in the key
    file and in that check (section 3).
13. **One machine pushes per volume and packed destination.**

## 1. What the operator does and sees

```toml
[destinations.cloudbox]
type      = "sftp"      # host, user and root as today
layout    = "packed"
encrypted = true
```

The key file is always `key.txt` beside the config file. Config load refuses:

- an `sftp` destination without `encrypted`. On `local` the key is optional
  and defaults to `false`. On `kopia`, which encrypts itself, it is refused;
- `encrypted = true` on any layout but `packed`, naming that layout;
- `type = "s3"`, `"b2"` or `"gcs"`, naming the cloud transport they wait for;
- `layout = "content-addressed"`, `crypt`, `checkers` and `force_path_style`.

**Every push looks for the key file first.** When the `key.txt` beside the
config holds a key and lies inside the pushed volume, once symlinks are
resolved, the push is refused and recorded as a refused run: the volume would
copy the key to the target, a `local`, `sftp` or `kopia` destination or another
machine. It looks at each push, so the agent's next one is stopped too. A
volume around an inner one that holds the key file is refused as well, and so
is one in which the index holds an exact copy of the key file under any name,
which the refusal names. A copy that differs in any byte, white space
included, goes unnoticed, and `kopia`, which reads the folder itself, can copy
a kit that was saved since the last index. `--config` or `SQUIRREL_CONFIG` moves the config, and the
key file with it. If the volume was synced while the key lay in it, the old key
opens what is there: delete those copies, make a new key and start a new root.
Every other command works in that state, `restore` and `recover` included.
`key new` refuses to write a key into a volume, with or without an encrypted
destination, since the first setup makes the key first.

The key file is read each time an encrypted destination is opened, so the
agent uses a new key at its next push. Without a key file, a push, restore or
verify fails and says first: save your kit as `key.txt` beside the config.

Squirrel states which keys the record, the key file and the kit hold or lack,
and never says to move, replace or delete one. A file without any key counts as
no key file. One that can't be read, such as a link to a disk that isn't
connected, only asks for that. One that doesn't parse gets one line that is
enough without a kit: keep a copy outside every volume, make each key one line
of plain text, correct the named line, and take it out only if that fails.
`status` and `config check` warn of both, and of a key file others can read.

- **`squirrel key new`** shows the kit, the whole new content of the key file
  (section 2), and writes the file only when the paste back from the password
  manager matches. A new kit is a new entry there, and the old ones stay. It
  runs only in a terminal. A paste ends with Ctrl-D, and a wrong one is asked
  for again.
- **`squirrel key check`** reads the kit from standard input, a terminal
  without echo (up to Ctrl-D) or a pipe. It names a key either side lacks, and
  a different first key (it names every file) or last key (it encrypts every
  new one). A match is recorded. A mismatch marks the keys an earlier check
  recorded and gives one advice whoever's kit it is, since adding a key loses
  nothing: keep both, copy what the key file lacks into it, in the order the
  keys were created, then save it as a new kit and check that. With no key
  file, the kit is to be saved as `key.txt`, after looking for a copy with any
  recorded key it lacks.

Both may wait long at their prompt, so `key check` reads the key file and the
record after the paste, and `key new` looks at both again before it writes: it
writes nothing over a changed key file, or one that lacks a key recorded
meanwhile.

No key is ever a command-line argument, and no command repeats one it was
given. A match, in either command, is recorded as an `audit` run whose
`kit-check` note lists the *key fingerprint* of every key in order: 16 hex
digits of the BLAKE3 hash of its public half as age prints it. The newest note
is what squirrel expects to find. It is part of the index, so a recovered
machine still has it:

- **The key file lacks a recorded key:** `status`, `key new` and a `key check`
  with nothing pasted say one line. Copy it in, to its place, from a kit that
  holds it. If no copy does, save the key file as a new kit and run
  `key check`, which records the key as lost. Until then `key new` refuses.
- **The last match is more than 30 days old,** or there is none, or the key
  file holds a key it didn't list (a `key new` that died before its record),
  and the config has an encrypted destination: `status` and the TUI show the
  line ``kit check due (last: 34 days ago): run `squirrel key check` ``.
  The age of a check holds nothing back. With no key file, they say to save the
  kit as `key.txt`, or to run `squirrel key new` for a first setup.

| What happened | What to do |
|---|---|
| First setup | `squirrel key new`, store the kit, set `encrypted = true`, then `squirrel sync <volume> --to <destination> --init`. |
| Replace a key | `squirrel key new`, and store the new kit as a new entry, keeping the entries you have. The next push encrypts to the new key. Nothing is uploaded again. |
| `key new` was stopped | Before it wrote the key file, at most a new kit holds a key that is not used. After that, the key is in the key file and `status` asks for a kit check. |
| The kit is lost, the machine lives | Copy the key file into the password manager again, then `squirrel key check`. |
| The machine is lost | On a new machine: restore the config, the server login and the host key line, and set every `env` secret. Save the kit as `key.txt` beside the config, readable only by you. Then `squirrel recover --from <destination> --execute`. |
| The key file and the kit are both lost | Nothing written so far opens. There is no back door. `squirrel key check` in a terminal, with no key file and nothing pasted, records an empty key list. Then `squirrel key new` works again, for an empty root. A pipe that gives nothing records nothing, since the tool that feeds it may have failed. |
| The wrong key file is in place | Every push, restore and verify of that destination is refused before it reads or writes a file (section 2). |
| A pack or an object on the destination is damaged or gone | `verify` raises the alarm, but no push sends it again. Cure on a packed destination: index, restore the offloaded files and index again, so that no later edit is replaced; then `squirrel destination reset <destination> --yes`, which refuses while such files are only there, and a sync, which sends every present file again. On `local` and `sftp`, move a damaged file away first and keep it, since a damaged pack may hold a file that did not restore; a sync fails by name on a damaged file it would write again. |

**Keep beside the kit** what that row needs: the config file, the server login
(the SSH key or password), the host key line and the value of every `{ env = …
}` secret. One unset variable fails the config load.

In the [reference setup](reference-setup.md) only the hub pushes to an
encrypted destination, so only the hub has a key file.

## 2. What is stored

```
<root>/
  .squirrel-naming                            root marker
  objects/<name("object", blake3)>            one file's content, padded
  packs/<name("pack", pack key)>              a tar.zst pack of small files
  packs/map-<run>                             placement map (JSONL)
  <name("volume", volume)>/.squirrel-volume   volume marker
  <name("volume", volume)>/index/run-<run>    manifest segment (JSONL)
  <name("volume", volume)>/.squirrel-index/index-<time>-run-<run>.db
  <name("volume", volume)>/.squirrel-staging/…  files on their way in
```

The root marker is staged in a volume's staging too. It counts as a marker
wherever squirrel asks whether a root is empty, so a wiped root takes
`destination reset` and `--init`.

Every file under an encrypted root is a binary age file, encrypted to one key:
markers, index snapshots and staged files included. It is about 1.6 KB larger
than its content, plus 16 bytes per 64 KiB (measured with age v1.4).

### The key file

```
# squirrel key file. A copy of this file is the recovery kit.
# key 1, created 2026-12-24
AGE-SECRET-KEY-PQ-1…
# key 2, created 2027-03-02
AGE-SECRET-KEY-PQ-1…
```

It is a standard age identity file (age calls a secret key an identity), so
the stock `age -d -i key.txt` reads it. Squirrel only ever adds a key at the
end, through a temporary file and a rename, readable only by its owner. A
comparison with a kit ignores comments and blank lines. Squirrel also accepts
white space around a line, as a saved kit may carry it; `age` refuses it, so
remove it before opening a file with `age`. Squirrel refuses a comment that
holds a secret key, since a joined line would hide the key there, and a key
that appears twice, since new files would go to the wrong one. `age` skips
such a comment without a word.

- **The last key encrypts every new file.** Encrypting needs only a key's
  public half, which squirrel derives in memory and never writes.
- **Every key is tried on a read,** so files from before a replacement open.
- **The first key names every file, for good.** BLAKE3 is the hash function
  squirrel uses everywhere; its keyed mode gives a hash that can't be
  computed without the key. The names show neither a path nor a content hash.
  `first key` is the parsed key as age prints it: upper case, no white space.

  ```
  naming_key      = BLAKE3_derive_key("squirrel destination artifact naming v2", first key)
  name(domain, x) = hex(BLAKE3_keyed(naming_key, domain || 0x00 || x))
  ```

### The root marker and a wrong key

The first `--init` push to an empty root writes `.squirrel-naming`. It holds
`{"naming":"keyed-blake3-v2","check":"<name("marker", "")>"}`. Squirrel reads
it every time it opens an encrypted destination:

- **No key opens it:** a push is refused. The key file belongs to another
  destination or lacks a key, or the marker is damaged, and the message says
  so. A marker that can't be read at all fails a push and counts the same for
  everything else. Restore,
  recover and verify go on when a volume's own marker opens, which proves the
  key file. To push again, move the marker away and run `--init`. When no
  volume marker opens either, move the root marker away and restore again.
- **A volume marker is damaged:** move it away, keeping it, and run `--init`,
  which writes it again. The message of a push and of `verify` says so.
- **`check` differs:** refused. The first key in the key file is not the one
  this root's names were derived from. When another key in the file is, the
  message names its line and fingerprint and says to move it above the others.
- **Missing, and the root holds files outside `.squirrel-staging`:** a push is
  refused. `--init` writes it back only if this volume's directory exists and
  its volume marker opens. Restore, recover and verify go on, since a file
  opens or it doesn't.
- **To encrypt what a clear destination holds,** declare a new destination
  under a new name with a new root, and restore offloaded files before the old
  one goes. The refusals a destination changed in place can end in say so, and
  none of them leads to a reset for it: a reset forgets the offloaded files,
  which only the old root holds.
- **The config and the root disagree** on whether it is encrypted: refused. A
  destination without `encrypted = true`, on either layout, refuses a root
  that holds `.squirrel-naming`.

**One pusher.** On the packed layout, encrypted or not, a push refuses a
volume marker that names another node. The refusal names both nodes and the
way out: recover the index, or give this one a root of its own. A marker
without a node name passes. Two machines would mix their run numbers in one
volume and rotate each other's index snapshots away. A recovered index keeps
its node name, so a rebuilt machine pushes on.

An index takes `node_name` when it is created, and a later change renames
nothing. A new index under the old name passes the check and is no way out:
its run numbers start again, so a push fails on an old map until they pass
it, and old and new segments interleave (tested).

### Padding

An exact size can identify a known file. So every object on an encrypted
destination is followed by zero bytes, inside the age file, by the Padmé rule
(Nikitin et al., PETS 2019):

```
E = floor(log2 L)        S = floor(log2 E) + 1
padded = L rounded up to a multiple of 2^(E - S);   padded = L when L < 2
```

It costs at most 3.125% from 64 KiB to 4 GiB and 1.6% above, about 1% of a
media-heavy archive (calculated). The index and the manifest segment hold the
real size, where a reader stops. Only objects are padded, with no setting.

## 3. Writing, evidence and verification

The encryption layer is a transport that wraps the local or sftp transport.
Opening a destination root gives two views of it, both behind the name guard
and the stall watcher. The *clear view* encrypts on a write and decrypts on a
read: markers, index snapshots, maps, segments, restore and recover use it. The
*stored view* shows the bytes as they lie on the destination: the landing uses
it for the size, the read-back and the server hash, and `verify` for its
hashes. The landing sends an artifact through the layer and gets back the size
and the hashes of the stored bytes. A source file is still checked against its
indexed BLAKE3 first (the drift check); the artifact store then pads an
object, and the layer encrypts and sends.

- **The in-line decrypt check.** While it sends, the layer decrypts its own
  output with the key file's key and compares. A file that doesn't open is
  never renamed onto its name. It costs CPU only.
- **The fingerprint is the hash of the stored bytes.** The layer hashes the
  ciphertext as it sends it, and reports that hash and the stored size to the
  landing. Before the rename, a local disk reads the staged file back and an
  sftp server runs its hash command; either must agree.
- **Verification decrypts no content.** It compares the stored bytes with
  the recorded fingerprint, so an sftp server with a hash command never sends a
  whole file. It needs the key file for the names and the marker. The check
  that a stored file's BLAKE3 equals its content hash or pack key applies to
  plain destinations only.
- **A file whose key the key file lacks is a finding.** Each upload record
  names the fingerprints of the root's first key, which names the file, and of
  the key that opens it. The pass compares the records with the key file before
  it opens the root, so the finding stands also when no marker opens, and it
  reads no header: stored bytes that hash to what the push recorded still open
  with the recorded key. It withdraws no verification stamp for a lacking key.
  The pass raises the alarm, names the key and gives both ways: copy what is
  missing into the key file from a kit that holds it and run `verify` again;
  if no kit holds it, declare a new destination under a new name with a new,
  empty root, sync to it with `--init`, and restore offloaded files before you
  remove the old one.

| Destination | Evidence at landing | Verify pass |
|---|---|---|
| `local`, encrypted | read-back of the ciphertext and the in-line check: `fingerprint-verified` | re-hashes the ciphertext |
| `sftp`, encrypted, with a hash command | the server's hash equals the one computed while sending, and the in-line check: `fingerprint-verified` | the server hashes again |
| `sftp`, encrypted, without one | `presence+size`, which never gates offload | presence |

**Offload** asks per file. A push writes the keys a file needs into its upload
record, and a file it adopts gets the key that really opened it. A record that
names keys counts only when each of them is in the key file as it is now and in
the last kit check, also when the config no longer calls the destination
encrypted; a missing or damaged key file holds none. On a destination the
config calls encrypted, a record without keys counts for nothing, and neither
does another machine's evidence. So a file whose keys are there is freed while
another's key is lost, and a key that comes back counts again once `key check`
has recorded it. `status` says how many files or packs on a destination need a
key that neither the key file nor the last check holds, and which key.

**A file already at its name** differs from what squirrel would send, because
age encrypts each file under a fresh random key. Squirrel looks at the name
first and sends nothing when a file is there. It is adopted only if it
decrypts to the expected content, an object's padding included, and has the
size squirrel writes for it, which costs a download. It is never replaced. Its
fingerprint is the hash of the downloaded bytes; on sftp the server's hash must
equal it.

## 4. Packs

- **The default `pack_size` is 128 MiB.** A restore of one small file reads
  its whole pack: about 11 seconds at 100 Mbit/s, not 43 (calculated).
- **The pack key stays the BLAKE3 of the compressed bytes before encryption,**
  so a pack has one key on every destination, as #221 needs.
- **Each pack is recorded as it lands.** Right after its landing is confirmed,
  one transaction writes its `packs`, `pack_members` and `remote_packs` rows
  with the fingerprint. So a push that fails after 6 of 20 packs sends the
  other 14 on the retry, and `verify` checks the 6.
- **The placement map follows the manifest segment.** A run's map has a line
  for every packed content that its segment names as present, including
  content an earlier run packed.
- **A map also lists what failed runs left.** It has a line for every member of
  each pack the destination records from a run that no successful sync of that
  run's volume has followed. The segment misses such a member when its file is
  deleted or changed before the retry, and when the failed push sent it beyond
  the changes: a row committed under a lower run id than a finished push, as a
  peer's push can do, is in no later run's changes. No table changes.
- **A reset destination with a wiped root starts over,** on both layouts. A
  volume's last success from before the destination's last reset counts as
  none once its map or receipt is gone. Without this, every volume but the
  first is refused, and so is the retry of a first push that died (tested).
- **A push relies only on what the root holds.** Before a packed push leaves
  a content out, it looks for every recorded object and pack, by name and
  size. Each one the root lacks loses its verified mark, so offload stops
  trusting it, and the push is refused when the volume's present files need
  one. Without this, the retry of a first push that died skips packs that are
  gone, and offload deletes the only copy (tested). On an encrypted
  destination the size is that of the age file holding the pack or the padded
  object: 1,643 bytes of header and nonce for one recipient, the bytes, and 16
  more for each 64 KiB chunk, of which there is at least one (tested).

## 5. Restore and recovery

Restore reads through the layer and takes the first `size_bytes` bytes of an
object. Every restored file must hash to its BLAKE3, as today. A pack that
breaks off or stops decrypting still yields the members ahead of the damage. `recover
--from` needs what section 1 lists for a lost machine.

**Without squirrel,** with the server login, age v1.3 or newer, sqlite3,
zstd, tar and Python's `blake3` package. The
[encryption page](../docs/src/content/docs/layouts/encrypted.md) has these
steps as commands to paste, with a short script for the names:

1. Save the kit as `key.txt`.
2. Derive the naming key and the names (section 2). Remove any white space
   around a line of `key.txt` first, which `age` refuses.
3. In the volume's `.squirrel-index/`, take the snapshot whose name sorts
   last; the time comes first in the name. Decrypt it with
   `age -d -i key.txt <snapshot> > index.db`, and ask `sqlite3 index.db` for
   each path with its size, its BLAKE3 and its pack key (empty for an object):

   ```sql
   SELECT CASE d.path WHEN '' THEN f.name ELSE d.path || '/' || f.name END,
          c.size_bytes, lower(hex(c.blake3)), (SELECT lower(hex(p.pack_key))
            FROM pack_members m JOIN packs p ON p.id = m.pack_id
            JOIN remote_packs r ON r.pack_id = p.id
           WHERE m.content_id = c.id AND r.destination = '<destination>' LIMIT 1)
     FROM files f JOIN folders d ON d.id = f.folder_id
     JOIN volumes v ON v.id = d.volume_id JOIN contents c ON c.id = f.content_id
    WHERE v.name = '<volume>' AND f.status IN ('present', 'offloaded');
   ```
4. For an object: `age -d -i key.txt objects/<name> | head -c <size> > file`.
   For a packed file:
   `age -d -i key.txt packs/<name> | zstd -d | tar -xOf - <blake3> > file`.
5. The file's BLAKE3 must be the one from step 3.

**If no snapshot opens,** decrypt every `index/run-<n>` of the volume and
replay them in run order for each path's BLAKE3 and size. The decrypted
`packs/map-<n>` files give a packed file's pack key. If that pack is gone,
the file is an object.

## 6. What we give up

- **A leaked key keeps opening old files.** A new key protects only what is
  written afterwards. Whoever holds the old key and can read the destination
  reads every older file and can test whether a known file is stored there,
  since the first key names every file. The only cure is a new root and a full
  upload.
- **Losing the key file and the kit loses the backup,** by design.
- **A kit that is out of date.** The paste in `key new` proves a copy, not a
  save. If the machine dies before a new key reaches the password manager,
  files written to that key are lost, and after `cloud_keep` pushes `squirrel
  recover` finds no snapshot it can open; the older files come back only by the
  replay of section 5. Only the kit check guards against it: it reminds, and
  until it lists the new key `offload` frees no file that needs that key.
- **An older key file still pushes.** A key file that lacks a later key passes
  both checks of the root marker and encrypts to its last key, the one that was
  replaced. Only the `status` line of section 1 says so.
- **An index restored from an old snapshot** numbers its runs below runs
  already on the destination. The replay of section 5 can then show an older
  state, and a push is refused when its number meets an older map (both
  tested). `squirrel recover` takes the newest snapshot.
- **No repair of a damaged destination.** A pack or object that `verify`
  reports is not sent again; the cure is the full upload of section 1.
- **What a stolen destination shows:** how many volumes and files there are,
  when each file landed, the run numbers, and the size of each pack, segment
  and map. A segment's size hints at how many files a run changed, and a push
  of one new photo makes a pack that shows the photo's size. An index snapshot
  on an *unencrypted* destination still lists every volume's paths (#219).
- **Reading one small file without its pack,** encrypted mirrors, the
  content-addressed layout (`pack_threshold = "1"` stores every non-empty file
  as an object), and every s3, b2 and gcs destination until squirrel has its
  own cloud transport.
- **Proof of who wrote a file.** age does not sign. A server can swap or
  replay segments, maps and snapshots; content must still hash to its BLAKE3.
  A server that lies about a hash is caught only by a download, as in a
  restore.
- **A level above 128 bits.** The random key age draws for each file is 128
  bits, the lowest level still counted as safe against quantum computers.

## 7. What the tests must cover

- **A lost machine.** Push two volumes to an encrypted destination, then
  delete the index database, the sources and the key file. With only the kit
  saved as `key.txt`, the config and the destination, `recover --execute`
  brings back every file byte for byte, and the recovered index pushes on.
  The same test recovers one file by the snapshot way of section 5, with the
  age library and SQLite.
- **Ciphertext everywhere.** After pushes of objects and packs, an index
  snapshot and a failed push, a walk of the encrypted root, with no list of
  names, finds only files that start with the age header, and every one outside
  `.squirrel-staging` opens. A push that died while it sent leaves the
  beginning of an age file in staging. No file or directory name holds a volume
  name, a content hash or a pack key.
- **Keys.** Files written before and after `key new` both restore. New files
  are encrypted to the last key. Names don't change when a key is added. Test
  vectors pin the naming derivation and the key fingerprint.
- **A wrong key.** A key file whose keys don't open the marker, and one whose
  first key differs, are refused before any file is written. A root that lost
  its marker refuses a push and still restores, and so does one whose marker
  is damaged. A root that holds only staging takes `--init`. A wiped root
  takes `destination reset` and `--init`.
- **The in-line check.** A layer that encrypts to a key outside the key file
  fails the landing; nothing is renamed or recorded.
- **Evidence.** On sftp, a staged file whose server hash differs is never
  renamed. A verify pass over an untouched encrypted destination is clean, on
  both transports, and reports a flipped byte. Foreign
  ciphertext at a name is never replaced, and adopted only when it decrypts to
  the expected content and, on sftp, the server's hash equals the download's.
- **Packs.** A push that fails after some packs sends only the missing ones on
  the retry, `verify` covers the landed ones, and the retry's map lists them,
  also when their files are gone by then. After a reset with a wiped root,
  every volume syncs again, in any order.
- **One pusher.** A push from a second node to a packed volume is refused and
  names both nodes. A marker without a node name passes.
- **Padding.** An object's stored size is its Padmé size plus age's overhead,
  and an object that isn't cut to its real size fails its BLAKE3.
- **Config and commands.** Each refusal of section 1. A missing key file names
  the kit first. `key new` writes nothing when the paste differs, and refuses
  without a terminal or when the key file lacks a recorded key. `key check`
  names a key missing on either side and a different first or last key; with
  no key file and empty input from a terminal it records an empty list, and
  `key new` works again; an empty pipe and a terminal that closes record
  nothing. The status lines appear and clear.
- **No rclone.** The crash and model suites from #217 run over encrypted and
  plain packed destinations on both transports, with no rclone on `PATH`.

## 8. Order of work and the documents that change

This pull request holds the design only, with its amendments to three other
design documents, and is merged first. Each package then gets its own branch
from `main` and its own pull request, merged with a merge commit after a
review and green pipelines. #221 and the two recovery fixes land on `main`
before package 1.

**`main` is safe after every package:** config load refuses `encrypted = true`
until package 4 lands, so nothing is ever written in the clear to a
destination that asked for encryption.

The order is 1; then 2 and 3 together; then 4 and 5 together; then 6. The two
packages of a pair share no file. 5 merges after 4 and does its walk by hand
then, because its status lines need an encrypted destination that loads. Every
package keeps the checks of `AGENTS.md` green, writes the reference pages for
what it adds or removes, and amends this document when the code proves it
wrong.

**1. Remove rclone, the content-addressed layout and the bucket code.**
- *Goal:* `local`, `sftp` and `kopia` destinations, two layouts, no rclone.
- *Owns:* the whole tree. It deletes the rclone wrapper and its config
  rendering, the rclone mirror path in `sync/sync.go`, the content-addressed
  handler, `sync/scanback.go` (after moving `captureTarget` out of it),
  `sync/s3reader*.go`, the s3, b2 and gcs schemas, the `crypt` block,
  `--shallow`, `checkers`, `force_path_style`, `test/integration/`, and rclone
  and SeaweedFS in the pipeline and `mise.toml`. It adds the `encrypted` key
  to the config and to the shared test fixtures, requires it on sftp and
  refuses `true`. It keeps the object code that the packed layout shares and
  the keyed naming in `sync/naming.go`, renames `Report.RcloneResult`, moves
  the shared fixtures to packed destinations on the native transports, runs
  the sftp contract tests against the in-process server, and sets the default
  `pack_size`. Every page, the README and `design/testbed.md` lose rclone,
  buckets and the content-addressed layout. The testbed's `cloudbox` becomes
  an OpenSSH `sshd` run by the current user on a loopback port, which also
  runs `sha256sum` (tried on macOS).
- *Accepted when:* no file outside `design/`, `SAFETY-AUDIT.md` and the
  migration history names rclone; no package imports minio or scrypt; the
  tests pass with no rclone on `PATH`; and a real `squirrel sync` and
  `squirrel restore` work on a packed `local` and a packed `sftp` destination.

**2. The key file.** Depends on 1.
- *Goal:* squirrel can read, create and extend a key file.
- *Owns:* a new `keys` package (the path beside the config, parse, generate,
  add a key, compare with a kit, the naming key, key fingerprints, the last
  key's public half), `go.mod`, and `age` in `mise.toml`.
- *Accepted when:* the key tests of section 7 pass, and a key file it writes
  opens a file made by the stock `age` command, and the reverse.

**3. Packs and one pusher.** Depends on 1.
- *Goal:* section 4, and the one-pusher rule of section 2.
- *Owns:* `sync/packed.go`, `sync/destination_marker.go`, `store/packs.go`,
  `store/remote_packs.go`, their tests, and `layouts/packed.md`.
- *Accepted when:* its tests of section 7 pass, and with the real program a
  push killed after some packs sends only the missing ones on the retry. A
  killed run blocks the next manual sync as "already running" until
  `squirrel runs fail <id>` or an agent restart.

**4. The encryption layer.** Depends on 2 and 3.
- *Goal:* sections 2, 3 and 5 work on an encrypted packed destination. It
  lifts the refusal of `encrypted = true`.
- *Owns:* `sync/` and `config/`. Config load puts `Encrypted` and the key
  file's path on the destination, so no call site changes. Docs:
  `reference/formats.md` with the new placement map rule and recovery query,
  `reference/on-disk-layout.md`, `reference/configuration.md`,
  `configuration/destinations.md` and `layouts/encrypted.md`. No file in
  `store/`, `status/` or `tui/`.
- *Accepted when:* its tests of section 7 pass on both transports, and one
  file is recovered from a real push with the stock tools alone.

**5. The key commands and the kit check.** Depends on 2; merges after 4.
- *Goal:* section 1's commands, record and status lines.
- *Owns:* `cmd/squirrel/key*.go`, `root.go`, `status.go` and
  `config_check.go`; the `kit-check` audit run in `store/runs.go` and
  `store/runs_audit.go`; `status/`, `tui/`; `reference/cli.md`,
  `concepts/runs.md`, and the command list in `ux-principles.md` §2. Of the
  pair, only this package may change `go.mod`.
- *Accepted when:* the command tests of section 7 pass, and `key new`,
  `key check` and the status lines were walked by hand in a terminal.

**6. The recovery proof and the documents.** Depends on 4 and 5.
- *Goal:* the lost-machine test, and documents that describe what was built.
- *Owns:* the lost-machine test, and the last pass over every document: the
  guides, `layouts/mirror.md` and `kopia.md`, the `configuration/` and
  `start/` pages, `index.mdx` and `README.md`; `reference-setup.md`
  (`cloudbox` as an encrypted packed destination that gates offload,
  `s3archive` waiting for the cloud transport, the hub's key file and kit),
  `testbed.md` and this document's status; SAFETY-AUDIT D2 closed, and the
  friction-log entries about rclone, buckets and encrypted mirrors annotated.
- *Accepted when:* the lost-machine test passes, the testbed walk of the
  reference setup works with `cloudbox` as an encrypted packed destination
  verified by `sha256sum`, and no page describes a feature as it used to be.
