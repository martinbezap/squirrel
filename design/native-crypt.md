# Native encryption: one key, the age format, and no rclone

*Built.* Where this document and the program differ, the program wins.

**Two formats.** A `local` or `sftp` destination says `format = "mirror"` or
`format = "encrypted"`, with no default, and an encrypted one is always packed.
The setting replaces `layout` and `encrypted`, and the packed layout without
encryption is gone. A choice between two things a person cares about, a tree
anyone can open or files only squirrel opens, is one setting; the combinations
the two keys allowed served nobody. A root that holds packed files that aren't
encrypted is refused and left as it is. Decisions 5 and 6 and section 1 read
accordingly.

This is step 3 of replacing rclone with squirrel's own code, after #210, #211
and [native-mirror.md](native-mirror.md) (#217). It deletes rclone and encrypts
packed destinations on `local` and `sftp` with squirrel's own code.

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
5. **The encrypted format is packed,** on `local` and `sftp`.
6. **Every `local` and `sftp` destination says its format.** s3, b2 and gcs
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
13. **One machine pushes per volume and encrypted destination.**

## 1. What the operator does and sees

```toml
[destinations.cloudbox]
type   = "sftp"      # host, user and root as today
format = "encrypted"
```

The key file is always `key.txt` beside the config file. Config load refuses:

- a `local` or `sftp` destination without `format`, and a `kopia` one with it,
  since kopia encrypts itself;
- `layout` and `encrypted`, saying what to write instead;
- `type = "s3"`, `"b2"` or `"gcs"`, naming the cloud transport they wait for;
- `crypt`, `checkers` and `force_path_style`.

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
Every other command works in that state, `restore` included.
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
is what squirrel expects to find. It is part of the index, so a restored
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
| First setup | `squirrel key new`, store the kit, set `format = "encrypted"`, then `squirrel sync <volume> --to <destination> --init`. |
| Replace a key | `squirrel key new`, and store the new kit as a new entry, keeping the entries you have. The next push encrypts to the new key. Nothing is uploaded again. |
| `key new` was stopped | Before it wrote the key file, at most a new kit holds a key that is not used. After that, the key is in the key file and `status` asks for a kit check. |
| The kit is lost, the machine lives | Copy the key file into the password manager again, then `squirrel key check`. |
| The machine is lost | On a new machine: restore the config, the server login and the host key line, and set every `env` secret. Save the kit as `key.txt` beside the config, readable only by you. Then `squirrel restore --whole-computer --from <destination> --execute`. |
| The key file and the kit are both lost | Nothing written so far opens. There is no back door. `squirrel key check` in a terminal, with no key file and nothing pasted, records an empty key list. Then `squirrel key new` works again, for an empty root. A pipe that gives nothing records nothing, since the tool that feeds it may have failed. |
| The wrong key file is in place | Every push, restore and verify of that destination is refused before it reads or writes a file (section 2). |
| A pack or an object on the destination is damaged or gone | `verify` raises the alarm, as does a push that finds one gone or at another size, but no push sends it again. Where no file here needs the lost bytes, `verify clear-alarm` ends the alarm (section 4). Cure on an encrypted destination: index, restore the offloaded files and index again, so that no later edit is replaced; then `squirrel destination reset <destination> --yes`, which refuses while such files are only there, and a sync, which sends every present file again. On `local` and `sftp`, move a damaged file away first and keep it, since a damaged pack may hold a file that did not restore; a sync fails by name on a damaged file it would write again. |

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
  everything else. Restore
  and verify go on when a volume's own marker opens, which proves the
  key file. To push again, move the marker away and run `--init`. When no
  volume marker opens either, move the root marker away and restore again.
- **A volume marker is damaged:** move it away, keeping it, and run `--init`,
  which writes it again. The message of a push and of `verify` says so.
- **`check` differs:** refused. The first key in the key file is not the one
  this root's names were derived from. When another key in the file is, the
  message names its line and fingerprint and says to move it above the others.
- **Missing, and the root holds files outside `.squirrel-staging`:** a push is
  refused. `--init` writes it back only if this volume's directory exists and
  its volume marker opens. Restore and verify go on, since a file
  opens or it doesn't.
- **To encrypt what a mirror holds,** declare a new destination
  under a new name with a new root, and restore offloaded files before the old
  one goes. The refusals a destination changed in place can end in say so, and
  none of them leads to a reset for it: a reset forgets the offloaded files,
  which only the old root holds.
- **The config and the root disagree** on the format: refused. A mirror refuses
  a root that holds `.squirrel-naming`, and either format refuses a root that
  holds packed files that aren't encrypted.

**One pusher.** On an encrypted destination a push refuses a
volume marker that names another node. The refusal names both nodes and the
way out: restore the index, or give this one a root of its own. A marker
without a node name passes. Two machines would mix their run numbers in one
volume and rotate each other's index snapshots away. A restored index keeps
its node name, so a rebuilt machine pushes on.

Two machines that each push their own volumes may share a root; a root per
machine is simpler. Both count runs from 1, so a push can meet the other's
placement map and passes once its number is free. One index knows one machine's
volumes, so `restore --whole-computer` ends with an error that names each volume the installed
index got nothing back for, unless it records a successful sync of the volume
and no file of it. The error offers another of that volume's own index copies.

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
read: markers, index snapshots, maps, segments and restore use it. The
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
  that a stored file's BLAKE3 equals its content hash applies to mirrors
  only.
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
config calls encrypted, a record without keys counts for nothing. So a file
whose keys are there is offloaded while another's key is lost, and a key that comes
back counts again once `key check` has recorded it. Another machine's report of
a destination frees nothing, so it needs no keys, and a machine that takes the
name of an old encrypted destination is judged as a peer. `status` says how many
files or packs on a destination need a key that neither the key file nor the
last check holds, and which key.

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
- **Files under 4 MiB are packed, and it is not a setting.** Pushes over SFTP of
  360 MB in 446 files took about 3 seconds from a threshold of 1 MiB up, best at
  4 MiB, and 20 seconds with every file an object. This was measured on a local
  connection, where a round trip costs almost nothing.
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
- **A reset destination starts over,** in both formats. A volume's last
  success from before the destination's last reset counts as none. Without
  this, every volume but the first is refused over a wiped root, so is the
  retry of a first push that died, and a mirror tree left in place gets only
  the changes (all tested).
- **A push relies only on what the root holds.** Before a push to an encrypted destination leaves
  a content out, it looks for every recorded object and pack, by name and
  size. Each one the root lacks loses its verified mark, so offload stops
  trusting it, and the push is refused when the volume's present files need
  one. Without this, the retry of a first push that died skips packs that are
  gone, and offload deletes the only copy (tested). On an encrypted
  destination the size is that of the age file holding the pack or the padded
  object: 1,643 bytes of header and nonce for one recipient, the bytes, and 16
  more for each 64 KiB chunk, of which there is at least one (tested).
- **A push says what it found gone.** Each object or pack the root lacks is
  recorded as lost, and the transaction that takes its verified mark raises the
  destination's alarm, whether or not the push is refused, and also while a file
  here holds the content. A push counts a recorded object or pack as sent, so
  once that file is deleted a later push succeeds, and only the alarm keeps the
  destination red (tested). The alarm needs no verified mark to take, since a
  restore of the index takes every mark (tested).
- **A loss carries its run and its acknowledgement.** `lost_run_id` on an
  upload record names the run that found the copy gone or changed,
  `loss_acknowledged_at_ns` when an operator acknowledged that. An acknowledged
  loss raises no alarm, is no finding of a pass and never counts as a copy.
  Only stamping a verification ends a loss, so losing the copy again is a new
  one (tested). A file a pass can't check against a loss on record is a finding, or
  named as acknowledged; a record without a fingerprint takes no stamp, so its
  loss stays (tested).
  - `verify clear-alarm` acknowledges every loss of the destination at once, and only
    when a finished `verify` reported each one. A pass writes its audit entry
    after its findings, so a loss that a push found, or a pass that hangs or
    was killed, makes `verify clear-alarm` change nothing until a later pass has named it
    (tested). A loss takes the run that finds it. A pass also puts its run on a
    loss no finished pass reported, since it is about to name it; a push leaves
    that loss with the pass that may still be running (tested).
  - `restore --whole-computer` and `db restore` keep every loss, drop every acknowledgement and
    put their own run on each, so `verify clear-alarm` waits for a `verify` to report it again:
    a copy can have come back and been lost again after the snapshot (tested).
  - A pass looks at the file of a record with a loss once more right before it
    stamps it, and stamps one that is still there, so a copy that
    went since the pass read it stays lost (tested). It also stamps a record
    only while it carries the loss it carried when the pass listed it, so a
    first loss recorded meanwhile stands (tested).
  - A pass whose run has ended, by `runs fail` or an agent's start, may have
    read its files long ago. The statements that stamp take its run and change
    nothing then, so no loss ends. What it finds wrong still takes the proof
    away and raises the alarm (tested).
- **A destination holding only acknowledged losses is not checked.** A pass in
  which every recorded object and pack is one ends no standing failure and dates
  no check. Reading the history drops the failure once nothing is left there to
  check: every copy on record is an accepted loss, no alarm stands and no lost
  content is a present file (tested). Otherwise `status` stays amber until a pass
  confirms something.
- **A clean pass keeps the alarm over an unconfirmed copy.** It clears no alarm
  while a record nobody acknowledged is lost, or has a fingerprint and no
  verified mark, or while no finished pass reported a lost mirror copy. It
  leaves the alarm of before a reset. The statement that clears judges all
  three (tested).

## 5. Restore

Restore reads through the layer and takes the first `size_bytes` bytes of an
object. Every restored file must hash to its BLAKE3, as today. A pack that
breaks off or stops decrypting still yields the members ahead of the damage. `restore
--whole-computer` needs what section 1 lists for a lost machine.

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
  restore --whole-computer` finds no snapshot it can open; the older files come back only by the
  replay of section 5. Only the kit check guards against it: it reminds, and
  until it lists the new key `offload` frees no file that needs that key.
- **An older key file still pushes.** A key file that lacks a later key passes
  both checks of the root marker and encrypts to its last key, the one that was
  replaced. Only the `status` line of section 1 says so.
- **An index restored from an old snapshot** numbers its runs below runs
  already on the destination. The replay of section 5 can then show an older
  state, and a push is refused when its number meets an older map (both
  tested). `squirrel restore --whole-computer` takes the newest snapshot.
- **No repair of a damaged destination.** A pack or object that `verify`
  reports is not sent again; the cure is the full upload of section 1.
- **What a stolen destination shows:** how many volumes and files there are,
  when each file landed, the run numbers, and the size of each pack, segment
  and map. A segment's size hints at how many files a run changed, and a push
  of one new photo makes a pack that shows the photo's size. An index snapshot
  on an *unencrypted* destination still lists every volume's paths (#219).
- **Reading one small file without its pack,** encrypted mirrors, the
  content-addressed layout, and every s3, b2 and gcs destination until squirrel has its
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
  saved as `key.txt`, the config and the destination, `restore --whole-computer --execute`
  brings back every file byte for byte, and the restored index pushes on.
  The same test reads one file by the snapshot way of section 5, with the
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
- **One pusher.** A push from a second node to an encrypted volume is refused and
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
- **No rclone.** The crash and model suites from #217 run over encrypted
  destinations on both transports, with no rclone on `PATH`.
