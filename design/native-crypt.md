# Native encryption: one key, the age format, and no rclone

*Proposed.* This is step 3 of replacing rclone with squirrel's own code, after
#210, #211 and [native-mirror.md](native-mirror.md) (#217). It deletes rclone
from squirrel and encrypts packed destinations on `local` and `sftp` natively.
Squirrel's own cloud transport is a later project.

## Decisions

All decided; nothing is open.

1. **The [age](https://c2sp.org/age) format.** age is an open file encryption
   format with a frozen specification, several implementations and a small
   command-line tool. A cut-off file fails to decrypt.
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
   on the encrypted bytes. A server's hash is evidence; `presence+size` never
   gates offload.
10. **Objects are padded,** always.
11. **Packs are not seekable.** The default pack size drops from 512 MiB to
    128 MiB, and a pack is recorded when it lands.
12. **A kit check is asked for every 30 days. It only reminds.** It never
    holds back offload credit, has no setting, and stays on its machine.

## 1. What the operator does and sees

```toml
key_file = "~/.squirrel/key.txt"   # optional; default: key.txt beside the config

[destinations.cloudbox]
type      = "sftp"
host      = "…"
user      = "…"
root      = "/squirrel"
layout    = "packed"
encrypted = true
```

Config load refuses:

- an `sftp` destination without `encrypted`. On `local` the key is optional
  and defaults to `false`. On `kopia`, which encrypts itself, it is refused;
- `encrypted = true` on any layout but `packed`, naming that layout;
- `type = "s3"`, `"b2"` or `"gcs"`, naming the cloud transport they wait for;
- `layout = "content-addressed"`, the `crypt` block, `checkers` and
  `force_path_style`;
- a key file inside a volume's path: the volume would copy it everywhere.

The key file is read each time an encrypted destination is opened, so a new
key takes effect at the next push without restarting the agent. Without one,
that push, restore or verify fails and names the two commands that write it.
A key file that other users can read is a warning in `status` and `config
check`, never a refusal.

- **`squirrel key new`** creates a key. It shows the kit, which is the whole
  new content of the key file (section 2), asks for it to be pasted back from
  the password manager, and writes the key file only when the paste matches.
  If a key file exists, the new key is added after the old ones. It prints a
  secret, so it runs only in a terminal.
- **`squirrel key check`** reads the kit from standard input, compares it with
  the key file and records the check. It says which key the kit lacks.
- **`squirrel key import`** reads the kit from standard input and writes the
  key file. It refuses to replace an existing one.

`check` and `import` accept a pipe from a password manager's command-line
tool, and don't echo on a terminal. No key is ever a command-line argument.

`key new` and `key check` record the time. When the config has an encrypted
destination and the last check is more than 30 days old, or there never was
one, `status` and the TUI show one line, and nothing else waits for it:

```
kit check due (last: 34 days ago): run `squirrel key check`
```

| What happened | What to do |
|---|---|
| First setup | `squirrel key new`, store the kit, set `encrypted = true`, then `squirrel sync <volume> --to <destination> --init`. |
| Replace a key | `squirrel key new`, and store the new kit in place of the old one. The next push encrypts to the new key. Nothing is uploaded again. |
| The kit is lost, the machine lives | Copy the key file into the password manager again, then `squirrel key check`. |
| The machine is lost | On a new machine: restore the config file, `squirrel key import`, then `squirrel recover --from <destination> --execute`. |
| The key file and the kit are both lost | Nothing opens. There is no back door. |
| The wrong key file is in place | Every push, restore and verify of that destination is refused before it reads or writes a file (section 2). |

Keep a copy of the config file beside the kit. The kit opens the files, but
only the config says where the destination is and what the volumes are called,
and a volume's directory can't be found without its name. In the
[reference setup](reference-setup.md) only the hub pushes to an encrypted
destination, so only the hub has a key file; the laptop and the HTPC see no
change.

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

Every file under an encrypted root is a binary age file, encrypted to one
key: markers, index snapshots and staged files included. Its modification
time is the time it landed. It is about 1.6 KB larger than its content, plus
16 bytes per 64 KiB (measured with age v1.4).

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
end. A comparison with a kit ignores comments and blank lines.

- **The last key encrypts every new file.** Encrypting needs only a key's
  public half, which squirrel derives in memory and writes nowhere.
- **Every key is tried when a file is read,** so files written before a
  replacement keep opening.
- **The first key names every file, for good.** BLAKE3 is the hash function
  squirrel uses everywhere; its keyed mode gives a hash that can't be
  computed without the key. The names show neither a path nor a content hash.

  ```
  naming_key      = BLAKE3_derive_key("squirrel destination artifact naming v2", first key line)
  name(domain, x) = hex(BLAKE3_keyed(naming_key, domain || 0x00 || x))
  ```

### The root marker and a wrong key

The first `--init` push to an empty root writes `.squirrel-naming`. It holds
`{"naming":"keyed-blake3-v2","check":"<name("marker", "")>"}`. Squirrel reads
it every time it opens an encrypted destination:

- **No key opens it:** refused. The key file belongs to another destination.
- **`check` differs:** refused. The first key in the key file is not the one
  this root's names were derived from.
- **Missing, and the root holds files:** a push is refused. `--init` writes it
  back only if this volume's directory exists and its volume marker opens.
  Restore and recover go on with a warning: a file opens or it doesn't.
- **The config and the root disagree** on whether it is encrypted: refused.

### Padding

An exact size can identify a known file. So every object on an encrypted
destination is followed by zero bytes, inside the age file, by the Padmé rule
(Nikitin et al., PETS 2019):

```
E = floor(log2 L)        S = floor(log2 E) + 1
padded = L rounded up to a multiple of 2^(E - S);   padded = L when L < 2
```

A file between 4 and 8 GiB then has one of 64 possible sizes. It costs at
most 3.1% from 64 KiB to 4 GiB and 1.6% above, about 1% of a media-heavy
archive (calculated). The index and the manifest segment hold the real size,
where a reader stops. Only objects are padded, and there is no setting.

## 3. Writing, evidence and verification

The encryption layer is a transport that wraps the local or sftp transport.
`openDestinationTransport`, the one function that opens a destination root,
returns it for an encrypted destination, so artifacts, markers and index
snapshots all pass through it. No layout sees ciphertext (the encrypted bytes).

```
source ─▶ BLAKE3 (drift check) ─▶ pad (objects) ─▶ age encrypt ─┬─▶ staged file, hashed as stored
                                                                └─▶ age decrypt ─▶ must equal what went in
```

- **The in-line decrypt check.** While it sends, the layer decrypts its own
  output with the key file's key and compares. A file that doesn't open is
  never renamed onto its name. It costs CPU only.
- **The fingerprint is the hash of the stored bytes.** The layer hashes the
  ciphertext as it sends it, and reports that hash and the stored size to the
  landing. Before the rename, a local disk reads the staged file back and an
  sftp server runs its hash command; either must agree.
- **Verification decrypts no artifact.** It compares the stored bytes with
  the recorded fingerprint, so an sftp server with a hash command is never
  downloaded from. It needs the key file for the names and the marker.
- **Reads decrypt.** One extra read, the hash of a file's stored bytes,
  serves the read-back and verify.

| Destination | Evidence at landing | Verify pass |
|---|---|---|
| `local`, encrypted | read-back of the ciphertext and the in-line check: `fingerprint-verified` | re-hashes the ciphertext |
| `sftp`, encrypted, with a hash command | the server's hash equals the one computed while sending, and the in-line check: `fingerprint-verified` | the server hashes again |
| `sftp`, encrypted, without one | `presence+size`, which never gates offload | presence and size |

The source still hashes to its indexed BLAKE3 (the drift check), the
ciphertext opens to those bytes, and the destination holds exactly that
ciphertext. This closes SAFETY-AUDIT D2 on the first two rows. A server that
lies about a hash is caught only by a download, as a restore does.

**A file already at its name** differs from what squirrel would send, because
age encrypts each file under a fresh random key. It is adopted only if it
decrypts to the expected BLAKE3, which costs a download, and it is never
replaced. Section 4 makes that case rare.

## 4. Packs

- **The default `pack_size` is 128 MiB.** A restore of one small file reads
  its whole pack: about 11 seconds at 100 Mbit/s, where 512 MiB took 43
  (calculated).
- **The pack key stays the BLAKE3 of the compressed bytes before encryption,**
  so a pack has one key on every destination, as #221 needs.
- **Each pack is recorded as it lands.** Right after its landing is confirmed,
  one transaction writes its `packs`, `pack_members` and `remote_packs` rows
  with the fingerprint. Today that happens at the end of the run, so a push
  that fails after 8 of 9 packs sends all 9 again and leaves packs that
  `verify` never sees.
- **The placement map follows the manifest segment.** A run's map has one line
  for every packed content that its segment names as present, including
  content an earlier run packed. A pack from a failed run so gets its lines
  from the next run that names its content, and no segment points at a pack
  that no map lists. No table changes.

## 5. Restore and recovery

Restore reads through the layer and takes the first `size_bytes` bytes of an
object. Every restored file must hash to its BLAKE3, as today. `recover
--from` needs the key file, so `key import` comes first.

**Without squirrel,** with age v1.3 or newer, zstd, tar and a BLAKE3 tool
(`b3sum`, or Python's `blake3` package):

1. Save the kit as `key.txt`.
2. Derive the naming key from the first key line, and the names from it
   (section 2). [formats](../docs/src/content/docs/reference/formats.md)
   shows both in Python and with `b3sum`.
3. In the volume's directory, decrypt each `index/run-<n>` with
   `age -d -i key.txt` and replay them in run order. That gives each path its
   BLAKE3 and size.
4. For an object: `age -d -i key.txt objects/<name> | head -c <size> > file`.
   For a packed file, decrypt the `packs/map-<n>` files to find its pack key,
   then `age -d -i key.txt packs/<name> | zstd -d | tar -xO <blake3> > file`.
5. `b3sum file` must print the BLAKE3 from step 3.

## 6. What we give up

- **A leaked key keeps opening old files.** Replacing a key protects only what
  is written afterwards. Whoever holds the old key and can read the
  destination reads everything written before, and can keep testing whether a
  file they hold is stored there, because the first key names every file. The
  only cure is a new root and a full upload.
- **Losing the key file and the kit loses the backup.** Nothing on the
  destination helps, by design.
- **A kit that is out of date.** The paste in `key new` proves the kit was
  copied, not that it was saved. If the machine dies before a new key reaches
  the password manager, files written to that key are lost. Only the kit
  check guards against it, and it only reminds.
- **What an encrypted destination still shows:** how many files there are,
  when each landed, the run ids, and the size of each pack. A push of one new
  photo makes a pack that shows the photo's size. #219 stays open: an index
  snapshot on an *unencrypted* destination lists every volume's paths.
- **Reading one small file without its pack,** and every s3, b2 and gcs
  destination until squirrel has its own cloud transport.
- **Encrypted mirrors and the content-addressed layout.** An encrypted mirror
  needs a tool to read any file and still shows every path and size.
  `pack_threshold = "1"` stores every non-empty file as an object.
- **Password-only recovery.** The key is random and has to be stored. In
  return it can't be guessed.
- **Proof of who wrote a file.** age does not sign files. A server can also
  swap or replay segments, maps and snapshots under each other's names;
  content is safe from that, because it must hash to its BLAKE3.
- **Secrets in the config.** Only the encryption key moves to a file here;
  passwords and tokens may still be literals.
- **A level above 128 bits.** The random key age draws for each file is 128
  bits, the lowest level still counted as safe against quantum computers.

## 7. What the tests must cover

- **A lost machine.** Push two volumes to an encrypted destination, then
  delete the index database, the sources and the key file. With only the kit
  text, the config and the destination, `key import` and `recover --execute`
  bring back every file of both volumes byte for byte. The same test recovers
  one file with the age library and the steps of section 5, without
  squirrel's restore code.
- **Ciphertext everywhere.** After pushes of objects and packs, an index
  snapshot and a failed push, every regular file under an encrypted root
  starts with the age header and opens with the key. The test walks the root
  and keeps no list of names.
- **Keys.** Files written before and after `key new` both restore. New files
  are encrypted to the last key. Names don't change when a key is added. Test
  vectors pin the naming derivation.
- **A wrong key.** A key file whose keys don't open the marker, and one whose
  first key differs, are refused before any file is written. A root that lost
  its marker refuses a push and still restores.
- **The in-line check.** A layer that encrypts to a key outside the key file
  fails the landing; nothing is renamed or recorded.
- **Evidence.** On sftp, a staged file whose server hash differs is never
  renamed. Verify reports a flipped byte on both transports. Foreign
  ciphertext at a name is adopted only when it decrypts to the expected
  content, and is never replaced.
- **Packs.** A push that fails after some packs sends only the missing ones on
  the retry, `verify` covers the landed ones, and the retry's map lists them.
- **Padding.** An object's stored size is its Padmé size plus age's overhead,
  and an object that isn't cut to its real size fails its BLAKE3.
- **Config and commands.** Each refusal of section 1. `key new` writes
  nothing when the paste differs and refuses without a terminal. `key check`
  names a missing key. `key import` refuses an existing key file. The status
  line appears after 30 days and clears with a check.
- **No rclone.** The crash and model suites from #217 run over encrypted and
  plain packed destinations on both transports, with no rclone on `PATH`.

## 8. Order of work and the documents that change

`ux-principles.md` §1, `native-mirror.md` and `design/README.md` are amended
with this proposal. Every other document changes in the package that owns it.

One branch, one draft pull request. Before package 1 starts, #221 and the
branch with the two recovery fixes (one index snapshot per volume and
destination; `recover` into an empty folder) are merged to `main`, and `main`
into this branch: package 1 rewrites lines that both touch.

Every package keeps `go vet ./...`, `go test ./...` and `golangci-lint run`
green, writes the reference pages for what it adds or removes, amends this
document when the code proves it wrong, and edits a shared test fixture only
if it owns it.

Package 1 runs alone, before everything. 2 comes before 4 and 5. 3, 4 and 5
come before 6, which runs alone. 2 and 3 may run together; so may 4 and 5,
also beside 3. Those pairs share no file.

**1. Remove rclone, the content-addressed layout and the bucket code.**
- *Goal:* three destination types (`local`, `sftp`, `kopia`) and two layouts,
  all written by squirrel's own transport or by kopia.
- *Owns:* the whole tree. It deletes `sync/rclone.go`,
  `sync/artifacts_rclone.go`, `sync/scanback.go`, `sync/s3reader*.go`,
  `config/rclone_obscure.go`, the rclone mirror path in `sync/sync.go`, the
  content-addressed handler, the s3, b2 and gcs schemas, the `crypt` block,
  `--shallow`, `checkers`, `force_path_style`, `test/integration/`, the
  SeaweedFS job in the pipeline, and the rclone and SeaweedFS lines in
  `mise.toml`. It keeps the object code that the packed layout shares and
  the keyed naming in `sync/naming.go`, renames `Report.RcloneResult`, moves
  the shared test fixtures to packed destinations on the native transports,
  and sets the default `pack_size`. The sftp contract tests keep the
  in-process server. Every page, the README and `design/testbed.md` lose
  rclone, buckets and the content-addressed layout. The testbed's `cloudbox`
  becomes an OpenSSH `sshd` run by the current user on a loopback port,
  which also runs `sha256sum` (tried on macOS).
- *Accepted when:* no file outside `design/`, `SAFETY-AUDIT.md` and the
  migration history names rclone; `go.mod` has no minio and no scrypt; the
  tests pass with no rclone on `PATH`; and a real `squirrel sync` and
  `squirrel restore` work on a packed `local` and a packed `sftp` destination.

**2. The key file and the config rules.** Depends on 1.
- *Goal:* squirrel can read, create and extend a key file, and the config
  says which destinations are encrypted.
- *Owns:* a new `keys` package (parse, generate, add a key, compare with a
  kit, the naming key, the last key's public half), `config/` (`key_file`,
  `encrypted`, the refusals of section 1), `reference/configuration.md` and
  `configuration/destinations.md`. Each encrypted destination carries the key
  file's path, so `sync` needs nothing new from the commands. It adds one
  refusal to `openDestinationTransport`, so that until package 4 lands an
  encrypted destination can't be opened, and so is never written in the clear.
- *Accepted when:* the config and key tests of section 7 pass, and a key file
  it writes opens a file made by the stock `age` command, and the reverse.

**3. Packs recorded as they land.** Depends on 1.
- *Goal:* section 4.
- *Owns:* `sync/packed.go`, `store/packs.go`, their tests, and
  `layouts/packed.md`. Nothing else.
- *Accepted when:* the pack tests of section 7 pass, and a push killed after
  some packs resumes without sending them again, run with the real program.

**4. The encryption layer.** Depends on 2.
- *Goal:* sections 2, 3 and 5: an encrypted packed destination can be pushed
  to, verified, restored and recovered from.
- *Owns:* the new layer and the rest of `sync/` except `packed.go` and its
  tests: transports, `artifacts_transport.go`, `naming.go`, the markers and
  the name guard, the object code, verify, restore and recover, and their
  call sites in `cmd/squirrel/` (`sync.go`, `restore.go`, `verify.go`,
  `recover.go`). Docs: `reference/formats.md`, `reference/on-disk-layout.md`
  and `layouts/encrypted.md`.
- *Accepted when:* the tests of section 7 on ciphertext, keys, a wrong key,
  the in-line check, evidence and padding pass on both transports,
  and one file is recovered from a real push with the stock tools alone.

**5. The key commands and the kit check.** Depends on 2.
- *Goal:* section 1's commands and reminder.
- *Owns:* `cmd/squirrel/key*.go`; schema version 35 with one `STRICT` table,
  `kit_checks`, holding the time of each check (`store/migrations.go`,
  `store/schema.sql`, a new `store/kit_checks.go`); `status/`, `tui/`,
  `cmd/squirrel/status.go` and `config_check.go`, `reference/cli.md`, and
  the command list in `ux-principles.md` §2.
- *Accepted when:* the command tests of section 7 pass, and `key new`,
  `key check` and the status line were walked by hand in a terminal.

**6. The recovery proof and the documents.** Depends on 3, 4 and 5.
- *Goal:* the lost-machine test, and documents that describe squirrel as it
  then is.
- *Owns:* the lost-machine test, and the last pass over every document:
  the syncing, verification, restore, recovery, offloading and agent guides,
  `layouts/mirror.md` and `kopia.md`, `configuration/config-file.md` and
  `index-snapshots.md`, `start/`, `index.mdx` and `README.md`;
  `reference-setup.md` (`cloudbox` as an encrypted packed destination that
  gates offload, `s3archive` waiting for the cloud transport, the hub's key
  file and kit), `testbed.md` and this document's status; SAFETY-AUDIT D2
  closed, and the friction-log entries about rclone, buckets and encrypted
  mirrors annotated.
- *Accepted when:* the lost-machine test passes, the testbed walk of the
  reference setup works with `cloudbox` as an encrypted packed destination
  verified by `sha256sum`, and no page describes a feature as it used to be.
