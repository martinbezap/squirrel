# Native encryption: age, one content layout, and seekable packs

*Proposed.* This is step 3 of replacing rclone with squirrel's own code.
Peer sync dropped rclone in #210, #211 made the mirror's evidence honest, and
[native-mirror.md](native-mirror.md) (#217) moved every `local` and plain
`sftp` destination onto squirrel's transport. What still needs rclone is
encryption, and the s3, b2 and gcs backends. This design removes rclone's crypt
overlay and encrypts natively on `local` and `sftp`. The S3 transport follows
it on its own branch; until it lands, encrypted s3, b2 and gcs destinations are
refused.

## Summary

- **One content layout.** The content-addressed layout is retired: it was the
  packed layout with every file stored as an object, which `pack_threshold = 0`
  still gives.
- **Encryption belongs to the packed layout.** A `crypt` block is accepted on
  a packed destination and refused on a mirror. An
  encrypted mirror needs a tool to read any file, yet its tree discloses every
  path, size and modification time. It also can't gate offload.
- **Squirrel encrypts every artifact itself, in the
  [age](https://c2sp.org/age) format** (`age-encryption.org/v1`), to hybrid
  post-quantum recipients (ML-KEM-768 with X25519). Recovery without squirrel
  needs the stock `age` command, zstd, tar and a BLAKE3 tool.
- **Two keys you hold, two keys the destination holds.** The *agent identity*
  lives on the machine that pushes; the *recovery kit* is printed once and kept
  offline. Either one opens `.squirrel-keys`, an encrypted file on the
  destination holding its random *data identity* and *naming key*. Every other
  file is encrypted to the data identity.
- **Changing a key rewrites one small file.** `destination rekey` re-encrypts
  `.squirrel-keys` to the new keys and starts a new data generation for new
  files. No artifact is rewritten or uploaded again, and every file, old and
  new, opens with the new keys.
- **Encrypted destinations are `local` and `sftp`, written natively.** rclone
  crypt is gone, and rclone never handles an encrypted destination. Encrypted
  s3, b2 and gcs destinations are refused at config load until the S3 transport
  lands.
- **Packs become seekable.** A pack is written as a run of zstd frames of about
  1 MiB. The placement map records each member's frame, so restoring one file
  reads one frame instead of the whole pack. Stock `zstd -d | tar -x` still
  reads a pack end to end.
- **Objects are padded** with Padmé before encryption, so a large file's size
  shows only to within a few percent. It costs about 1% of storage on a
  media-heavy archive.

## Why not rclone's format

rclone crypt did the job, but squirrel inherited its limits:

- **Truncation goes unnoticed.** The format has no end-of-file marker, so a
  file cut at a 64 KiB block boundary decrypts cleanly as a shorter file.
  Objects are saved by squirrel's BLAKE3 check on restore; manifest segments,
  placement maps and snapshots only by parsing.
- **One key for everything, derived from a password** with fixed scrypt
  parameters. Anyone holding the ciphertext can guess passwords offline, and a
  password change means re-encrypting every file.
- **One implementation.** The format is specified by rclone's documentation and
  read by rclone.
- **Source modification times leak.** rclone carries each file's mtime onto
  the stored copy.

age fixes each of these:

- It has a frozen, published specification, test vectors, several independent
  implementations, and a command-line tool in most distributions.
- Its payload is ChaCha20-Poly1305 in 64 KiB chunks, with a fresh key per file
  and a flagged last chunk, so truncation fails authentication.
- ChaCha20 is fast on NAS processors without AES instructions.
- It encrypts each file to any number of recipients.
- Since v1.3 it has post-quantum recipients. Backups are the data a
  "record now, decrypt later" attacker wants.

The key layout in section 2 fixes the password: every key is random, and
changing one rewrites a single small file.

Considered and rejected: libsodium's secretstream in a format of squirrel's own
(better context binding, but squirrel would own a format and its recovery tool),
Tink streaming encryption (keyset machinery built for services, no general
decrypt command), OpenPGP (GnuPG and RFC 9580 modes don't interoperate, large
attack surface), and staying byte-compatible with rclone crypt (the weaknesses
above). Kopia bundles content addressing, packing and encryption the same way
this design does; squirrel keeps what kopia doesn't offer: recovery with stock
tools, and BLAKE3 evidence that gates offload.

## Scope

**In scope:**

- retiring the content-addressed layout;
- the `crypt` block's new shape, and its refusal on mirrors, kopia, s3, b2 and
  gcs;
- the encryption layer in the transport's artifact store;
- keys: generation, the recovery kit, `.squirrel-keys` and its copies,
  recipient pinning, and rekeying;
- secrets in config: every secret field takes `{ file = … }` or
  `{ env = … }`, never a literal;
- the names derived from the naming key;
- evidence, verify, restore and recover on encrypted destinations;
- the recovery drill, and a current drill as a condition for offload credit;
- Padmé padding of objects;
- seekable packs, encrypted or not, with ranged reads on `local` and `sftp`;
- the recovery procedure without squirrel.

**Out of scope:**

- **The S3 transport.** It follows on its own branch. Until it lands, config
  load refuses `crypt` on s3, b2 and gcs, and rclone-backed packed destinations
  keep streaming packs end to end.
- **Mirrors, kopia, and peer sync.** An encrypted mirror is refused; kopia
  encrypts its own repository; peer sync runs between machines that hold the
  plaintext anyway.

In the [reference setup](reference-setup.md), `cloudbox` becomes an encrypted
packed destination written natively over sftp and verified by its server's
`sha256sum`. `s3archive` can't be encrypted until the S3 transport lands.

## What changes for the operator

- **The `crypt` block names keys, not passwords:**

  ```toml
  [destinations.offsite.crypt]
  identity = { file = "~/.squirrel/keys/agent-20260929T101500Z" }  # written by keygen
  recovery = "age1pq1…"   # its private half is the recovery kit
  ```

  `password`, `password2` and `obscured` are gone. Several destinations may
  name the same keys; each still gets its own data identity and naming key.
- **`squirrel destination keygen`** creates both keys. It writes the agent
  identity to a key file, shows the recovery kit, asks for it back to prove it
  was stored, and prints the block above. `--agent` creates a new agent
  identity only, and `--recovery` a new kit only, for replacing one key and
  keeping the other.
- **No secret is written into the config file.** Every secret field (the
  `crypt` identity, sftp and kopia passwords, bucket credentials, agent and
  peer tokens) takes `{ file = … }` or `{ env = … }`, and a literal is refused
  at config load (section 8).
- **An encrypted destination gates offload only while its drill is
  current.** From the first push until the first drill, and whenever the
  drill is overdue, it earns no offload credit (section 5).
- **One machine pushes to an encrypted destination.** A second machine's push
  is refused (section 2).
- **Encrypted mirrors are refused** at config load, with a message naming the
  packed layout.
- **Encrypted s3, b2 and gcs destinations are refused** at config load, with a
  message naming the S3 transport they wait for.
- **`layout = "content-addressed"` is refused** at config load, naming
  `layout = "packed"` with `pack_threshold = 0` as the way to keep an object
  per file.
- **`local` accepts `crypt`,** so an encrypted USB disk works.
- **Nothing old is read.** There is no reader for rclone's crypt format or for
  single-frame packs; nothing uses them yet.
- **Recovery without squirrel** needs age v1.3 or newer (older clients need the
  `age-plugin-pq` compatibility plugin), zstd, tar, and BLAKE3 (`b3sum`, or
  Python's `blake3` package). The procedure is in
  [formats](../docs/src/content/docs/reference/formats.md).
- **An encrypted destination discloses less:** no source modification times,
  and no path on any layout. Object sizes show only to within a Padmé bucket.
  Counts and timing stay visible (section 1).

## 1. What an encrypted destination holds

Every file squirrel writes under an encrypted root is an age file. Names are
fixed, keyed, or carry only a run id:

```
<root>/
  .squirrel-keys                               # to agent + kit: naming key, data identities, recipients
  objects/<name("object", blake3)>             # to the data identity: the content, padded
  packs/<name("pack", pack key)>               # to the data identity: zstd frames of a tar
  packs/map-<run>                              # to the data identity: placement map (JSONL)
  <name("volume", volume)>/.squirrel-keys      # a byte-identical copy of the root's
  <name("volume", volume)>/.squirrel-volume    # to the data identity: volume marker
  <name("volume", volume)>/index/run-<run>     # to the data identity: manifest segment (JSONL)
  <name("volume", volume)>/.squirrel-index/index-<time>-run-<run>.db
                                               # to the data identity: ride-along index snapshot
  <name("volume", volume)>/.squirrel-staging/run-<run>/<hex>
                                               # in-flight artifacts
```

- **Two kinds of age file.** `.squirrel-keys` is encrypted to the pinned pair
  of recipients: the agent's and the recovery kit's. Every other file, index
  snapshots included, is encrypted to the destination's newest data identity.
  All of them are `mlkem768x25519`, and age refuses to mix
  post-quantum and classic recipients in one file, so a classic key can't be
  added by mistake.
- **No armor.** Files are binary.
- **Context binding.** age authenticates a file, not its name. Objects and
  packs are bound by content: after decryption they must hash to the BLAKE3 or
  pack key their name was derived from. Segments, maps, snapshots and volume
  markers carry their volume and run id inside the plaintext, and a reader
  refuses one whose inner id disagrees with its name. That stops a server from
  replaying an old segment under a newer run's name. Every copy of
  `.squirrel-keys` is byte-identical to the one in the local store (section 2).
- **Modification times** are the landing time, never the source file's.
- **Sizes.** An artifact costs about 1.6 KB of header (one post-quantum
  stanza), a 16-byte nonce, and 16 bytes per 64 KiB; `.squirrel-keys` carries
  two stanzas, about 3.2 KB. Files below `pack_threshold` show
  only as part of a pack's size; objects are padded (below). A segment's or
  placement map's size follows how many paths its run changed, and a
  snapshot's follows the size of the index. Counts, run ids and upload times
  stay visible.
- **Paths through other destinations.** One leak predates this design and
  stays for now, tracked in #219: the index snapshot that rides
  along to a plaintext destination is the whole index, so it lists the paths
  of every volume the machine indexes, including volumes that only go to
  encrypted destinations.

### Padding objects

Keyed names hide which content an object holds, but an exact size can still
identify a known file: a 4.37 GB file is recognizable by size alone. Every
object is therefore padded before encryption with **Padmé**, a padding rule
from Nikitin et al., "Reducing Metadata Leakage from Encrypted Files and
Communication with PURBs" (PETS 2019). age itself doesn't pad.

```
E = floor(log2 L)          # the power of two the length L falls in
S = floor(log2 E) + 1      # bits of precision kept
padded = L rounded up to a multiple of 2^(E - S)
```

- **What it hides:** a size reveals about log2 log2 L bits instead of
  log2 L. There are 64 possible sizes between 4 and 8 GiB: the 4.37 GB file
  becomes 4,429,185,024 bytes, in a 64 MiB bucket shared with many other files.
- **What it costs:** at most 3.1% (about 1.5% on average) for objects between
  64 KiB and 4 GiB, at most 1.6% (about 0.8%) above 4 GiB. The rule's 11%
  worst case needs a file a few bytes long, and objects start at
  `pack_threshold` unless it is set to 0. A media-heavy archive pays about 1%
  overall.
- **The padding is zero bytes after the content, inside the age payload.** The
  manifest's `size_bytes` says where the content ends, so recovery is
  `age -d … | head -c <size>`, and the BLAKE3 check catches a forgotten `head`.
- **Only objects are padded.** A pack's size is already the compressed sum of
  its members; the other files disclose counts, which stay visible anyway.
- Padding is always on, like every privacy property, with no key to turn it
  off.

## 2. Keys

```
 KEPT BY YOU                               ON THE DESTINATION
 ───────────                               ──────────────────

 agent identity ───┐
 config or env of  │   either one opens    ┌──────────────────────────────┐
 the pushing       ├─────────────────────▶ │ .squirrel-keys               │ ◀── byte-identical copies:
 machine           │                       │   naming key                 │     every volume directory,
                   │                       │   data identity, one per     │     the local store, and so
 recovery kit ─────┘                       │   generation                 │     every index snapshot
 offline: paper or                         │   the recipient pair         │
 a password manager                        └───────┬──────────────┬───────┘
                                                   │              │
                                     derives names │              │ opens
                                                   ▼              ▼
                                  objects/…   packs/…   <volume>/index/run-…   packs/map-…
```

| Key | Secret | How many | Where it lives | Opens |
|---|---|---|---|---|
| agent identity | yes | one per pushing machine | a key file on that machine, or its environment | `.squirrel-keys` |
| recovery recipient | no, but unpublished (below) | one, which destinations may share | config | nothing: it is the kit's public half |
| recovery kit | yes | one | offline: paper or a password manager | `.squirrel-keys` |
| data identity | yes | one per destination and generation | inside `.squirrel-keys` | every other file on the destination |
| naming key | yes | one per destination | inside `.squirrel-keys` | nothing: it derives object, pack and volume names |

- **Config load refuses** a `crypt` block missing either key, a recipient that
  isn't `mlkem768x25519`, or a recovery recipient equal to the agent's own.
  Both keys are required because the most dangerous encrypted backup is one
  nobody can open. The cost is that setup doesn't finish until the kit is
  stored. That is a safety property, so it has no flag.
- **The agent recipient is derived** from the identity; config never lists it.
- **The recovery recipient opens nothing, but it stays unpublished.** age
  proves who can read a file, never who wrote it: whoever knows a recipient
  can write a file that opens for its identity. On the pushing machine the
  store's copy catches a replaced `.squirrel-keys`; on a rebuilt machine
  nothing does (section 9). So squirrel keeps the recipient where it already
  is: in config and, encrypted, inside `.squirrel-keys`. An age header doesn't
  show whom a file is for, and squirrel writes the recipient to no
  destination in the clear, no log and no run; messages name a recipient by a
  short fingerprint.
- **Every key is 256 random bits,** so none can be guessed offline. Squirrel
  generates the data identity and the naming key; neither is derived from a
  key you hold.
- **A second hardware recipient isn't possible yet.** age's hybrid recipient
  for hardware keys (`age1tagpq1…`) exists, but `age-plugin-yubikey` doesn't
  produce it (checked 2026-09-26), and a classic `age1tag1…` can't share a file
  with post-quantum recipients. When it is possible, adding one rewrites
  `.squirrel-keys` alone.

### `.squirrel-keys`

- **Created** by the first `--init` push to an empty root: squirrel generates a
  naming key and a data identity (generation 1), and encrypts them to the
  configured recipient pair.
- **Its plaintext is an age identity file.** age skips lines starting with
  `#`, so the decrypted file opens every other file on the destination
  directly. Squirrel reads the `#` lines:

  ```
  # squirrel-keys v1
  # naming-key 9a3e…                  (64 hex digits)
  # recipient agent age1pq1…
  # recipient recovery age1pq1…
  # generation 1 2026-09-28T10:00:00Z
  AGE-SECRET-KEY-PQ-1…
  # generation 2 2027-03-02T08:15:00Z
  AGE-SECRET-KEY-PQ-1…
  ```

  New artifacts are encrypted to the newest generation. A generation is never
  removed: it is the only key to the files written under it.
- **One ciphertext, many copies.** Squirrel writes the same bytes to the root,
  to every volume directory when it is created, and to the local store, in a
  new `STRICT` table keyed by destination and version. The store keeps the
  ciphertext, not the keys: every push decrypts it in memory with the agent
  identity. So the keys ride along inside every index snapshot on every
  destination, including unencrypted ones, and disclose nothing there.
- **The store keeps every version.** A rekey adds a row and never replaces
  one, so the file as it was before any rekey stays in the store and in every
  later snapshot. A version is about 7.5 KB.
- **Every push compares** the root's copy and its volume's copy with the
  store's newest version, byte for byte (a read of about 7.5 KB each: two
  stanzas, and two recipients of 1,959 characters).
  - A missing copy is written back from the store's.
  - A copy equal to an earlier version is refused as a rekey that stopped
    partway, which running `rekey` again finishes.
  - A copy equal to no version is refused: something else wrote it.
  - A store without a copy refuses the push, unless the root is empty and
    `--init` is given. Either this machine was rebuilt, and the message
    points at `recover --from`, or another machine pushes to this
    destination.
- **One machine pushes to an encrypted destination.** Only its store holds
  `.squirrel-keys`. A packed root has one writer with or without encryption,
  because its names carry the pushing machine's run ids (`packs/map-<run>`,
  `index/run-<run>`). Other machines reach the destination through that
  machine, as the edges reach `cloudbox` through the hub.
- A root holding anything else without `.squirrel-keys` is refused, as today.
  So is a `.squirrel-keys` that isn't an age file (rclone era), or whose first
  line isn't `# squirrel-keys v1`.
- Names come from
  `name(domain, x) = hex(BLAKE3_keyed(naming_key, domain || 0x00 || x))` as
  today; only the key's source changes.
- **The cost of the indirection:** if every copy is gone (the root's, every
  volume directory's, the store's, and the store's inside every snapshot on
  another destination), nothing opens, because the data identities exist
  nowhere else. A snapshot on the destination itself is encrypted to a data
  identity, so it is no way back to that destination's keys. The copies make
  that a loss of every piece of metadata squirrel wrote, not of one file.

### Recipient pinning and `destination rekey`

- The recipient pair in `.squirrel-keys` is authoritative. A push whose
  configured pair differs is refused, naming both by a short fingerprint, so a
  config edit can't silently drop the recovery recipient.
- **`squirrel destination rekey <destination>`** is the explicit change. It
  decrypts `.squirrel-keys` with the agent identity, or with the recovery kit
  supplied on stdin, adds a new data generation, and encrypts the result to
  the newly configured pair. It records the new version in the store, writes
  every copy on the destination (staged, then renamed over the old one), and
  leaves an audit run.
- **A rekey checks its own output before any rename.** It decrypts the new
  file with the agent identity and refuses to go on unless the naming key and
  every earlier generation are in it unchanged, and the header carries
  exactly two stanzas. The agent can't open the kit's stanza, so the kit's
  way in is proven by the next drill.
- **Every rekey makes the drill due at once** (section 5), whichever key
  changed, because it rewrites the file the kit must open.
- **No artifact is touched.** The old generations stay in the file, so every
  file ever written, snapshots included, opens with the new keys. A rekey is
  one small write per volume directory, however large the destination.
- **Every rekey starts a new generation,** with no flag. A rekey means a key
  you hold changed. If that key leaked, its holder could have read the old
  `.squirrel-keys`, so new files go to a data identity it never saw.
- **The naming key stays.** Every name on the destination derives from it,
  and a new one would mean renaming every file or looking under two names
  (section 9).
- A rekey that stops partway leaves copies that differ, and pushes refuse
  until `rekey` runs again, which is safe to repeat.

| What happened | What still works | What to do |
|---|---|---|
| agent identity lost (the hub died, its config with it) | the kit opens `.squirrel-keys`, and so every file | `recover --from` with the kit, `keygen --agent`, then `rekey`. Every file, old and new, opens with the new agent identity. |
| recovery kit lost | the agent pushes, verifies and restores as before | `keygen --recovery`, then `rekey`. Every file opens with the new kit. |
| a key leaked | everything | a new key of that kind (`keygen --agent` or `keygen --recovery`), then `rekey`. Files written afterwards use a generation the leaked key never opened; files written before stay readable to whoever holds the leaked key and their ciphertext (section 9). If the pushing machine was compromised, replace both keys: the kit passes through it at every drill (section 5). |
| both lost | nothing | by design, there is no back door |

## 3. Writing an artifact

The encryption layer sits in the one place every artifact passes through: the
landing in `transportArtifacts`. A layout never sees ciphertext.

**Staging** streams the source through a single pass:

```
source ─▶ BLAKE3 (drift check) ─▶ pad (objects) ─▶ age encrypt ─┬─▶ BLAKE3 + server hash ─▶ staged file
                                                (data identity) └─▶ age decrypt ─▶ strip ─▶ BLAKE3
```

- **The drift check** is today's: the plaintext must hash to the indexed sum.
- **Padding** follows the content of an object; the in-line check strips it by
  the known size before hashing.
- **The in-line decrypt check** proves the bytes sent open with the data
  identity and yield that same sum. An artifact has no other stanza, so this
  covers every way into it; the kit's way in is `.squirrel-keys`, which the
  drill checks (section 5). It costs CPU only, no extra I/O.
- **The ciphertext BLAKE3** becomes the artifact's expected fingerprint. The
  landing confirms it before the rename: a local disk reads it back, and an
  sftp server with a hash command hashes the staged ciphertext, which must
  equal the hash squirrel computed while sending.
- **Landing** is `Put` of the staged name, then flush, confirm and rename, as
  `transportArtifacts` does now. A staged artifact that fails the in-line
  check or the confirmation is never renamed.

**Adoption.** An artifact already at its name has someone else's ciphertext,
since age draws a fresh file key each time. It is adopted only if it decrypts
with one of the destination's data identities to the expected BLAKE3. Its
ciphertext fingerprint is then recorded. Anything else is refused, and squirrel
never replaces it. Because a rekey keeps every generation, an orphan written
before a rekey is adopted like any other.

**Packs** are hashed before encryption, so the pack key and a retry within a
run stay reproducible even though the ciphertext differs each time.

## 4. Evidence and verification

Verification never decrypts. It compares ciphertext against the fingerprint
recorded when the file landed, so it works without the kit and doesn't have to
download every file.

| Destination | Evidence at landing | Verify pass |
|---|---|---|
| `local` + crypt | read-back of the ciphertext, plus the in-line decrypt check: `fingerprint-verified` | re-hashes a rotating slice of ciphertext |
| `sftp` + crypt, with a hash command (cloudbox, with `hash_algo = "sha256"`) | the server's hash of the staged ciphertext, equal to the hash squirrel computed while sending, plus the in-line decrypt check: `fingerprint-verified` | the server re-hashes, compared with the recorded fingerprint |
| `sftp` + crypt, without one | `presence+size`, which never gates offload | presence and size |

- **Squirrel knows the expected ciphertext hash** because it produced the
  ciphertext. The server's algorithm (`md5`, `sha1`, `sha256` or `blake3`) is
  computed alongside BLAKE3 while sending.
- **The chain back to the source bytes:** the source hashes to its indexed
  BLAKE3 (the drift check), the ciphertext opens to that BLAKE3 (the in-line
  check), and the destination holds exactly that ciphertext (the confirmed
  fingerprint), at landing and at every verify pass.
- **This closes SAFETY-AUDIT D2** on `local` and on sftp with a hash command.
  Together, the in-line check and the confirmed fingerprint give
  decrypt-correctness without downloading anything.
- **A server hash is the server's answer.** It catches corruption on the way
  and at rest. A server that lies about it is caught only by a download, as
  restore and the drill do.
- **Decryption happens only** in the write-time check, adoption, reading
  `.squirrel-keys`, restore, recover and the drill.
- `cloudbox` moves from "can't gate offload" (an rclone crypt mirror) to
  `fingerprint-verified`: its server runs `sha256sum`.

## 5. The recovery kit and the drill

- **`squirrel destination keygen`** generates an agent identity and a recovery
  identity. It writes the agent identity to a new key file under
  `~/.squirrel/keys/` (or `--out <path>`), with the checks of section 8, so
  that secret never passes through a terminal. It prints the recovery kit:
  the identity string (about 80 characters) with a short note on what it
  opens and where the procedure lives. It then asks for the kit back and
  compares it, so a transcription mistake shows up while it is still
  harmless. Only then does it print the `crypt` block. `--agent` and
  `--recovery` generate one of the two keys only; `--recovery` asks for the
  kit back the same way. The check has no flag to skip it; a scripted setup
  answers it on stdin.
- **`squirrel verify --recovery-kit <file|-> [<destination>]`** is the drill.
  It decrypts the root's `.squirrel-keys` with the kit alone, then opens the
  newest segment of each volume and a sample of recent artifacts with the data
  identities inside, and leaves an audit run. Without a destination it drills
  every encrypted destination whose recovery recipient the kit matches, so
  destinations sharing a kit take one drill. A password manager can feed it:
  `<read the kit> | squirrel verify --recovery-kit -`.
- **The drill runs on a machine that reaches the destination.** In the
  reference setup that is the hub, so the kit passes through the hub's memory
  once a month. Squirrel writes it to no disk, log or run. A hub that was
  compromised while a drill ran holds both keys.
- **The drill is asked for monthly.** Only a human can prove the kit still
  exists and still opens the destination, since the agent never holds it. This
  is the one routine act squirrel asks of a person, an exception recorded in
  [ux-principles](ux-principles.md) §1.
  - `recovery_drill_every` in the `crypt` block sets the cadence: `720h` by
    default, counted from the last drill. A destination that has never been
    drilled is overdue from its first push, and `status` says "recovery
    drill: never run".
  - The reminder starts when three quarters of the cadence have passed (day
    23 of 30 by default): `status` and the TUI show the destination as
    needing attention, naming the command, and every push run for it carries
    a warning. It clears with the next drill.
  - The drill has no opt-out. It is a safety property, so it is always on.
    The longest cadence is 366 days (`8784h`), and config load refuses a
    longer one: a cadence of ten years would be an opt-out.
- **A current drill is a condition of offload credit.** `keygen`'s
  confirmation proves the kit was copied down, but not that the configured
  `recovery` recipient is that kit's public half, nor that the kit opens this
  destination; only a drill proves that, and only a recent drill proves the
  kit still exists. So a destination earns offload credit only while its
  current kit has been drilled within the cadence: an unproven kit may not
  stand behind deleting the other copy.
  - An overdue drill holds offload credit alone. Pushes, verify and restore
    run as usual, and nothing turns red.
  - The offload gate refuses with the reason, naming
    `squirrel verify --recovery-kit`. The reminder's quarter-cadence lead
    means a drill in time never stalls an offload.
  - A durability pull carries the destination's last drill time and cadence,
    as it carries the verify cadence, so a machine gating on relayed evidence
    stops crediting it at the same moment, without waiting for another pull.
  - A drill counts for the version of `.squirrel-keys` it opened. Every
    `rekey` writes a new one, so after any rekey the drill is overdue at
    once, and offload credit waits for it.
- The in-line check proves every artifact opens with its data identity; the
  drill proves the kit opens `.squirrel-keys`, which holds them all. Together
  they cover every file.

## 6. Seekable packs

Today a pack is one zstd frame over a whole tar of up to 512 MiB, and the
placement map records offsets in the uncompressed tar. Restoring one member
downloads the pack and decompresses it from the start.

**Format:**

- The pack writer starts a new zstd frame before a member that would take the
  current frame past 1 MiB of uncompressed bytes, unless the frame is still
  empty. A member above 1 MiB (up to `pack_threshold`) therefore sits alone in
  its frame. The tar's end-of-archive blocks close the last frame.
- Concatenated frames are a valid zstd stream, so `zstd -d | tar -x` reads a
  pack as before.
- Frame boundaries depend only on member order and sizes, and encoder
  concurrency stays pinned to one. The pack key, the BLAKE3 of the compressed
  bytes, stays reproducible.
- **Placement map** lines gain three fields. `offset` and `length` keep their
  meaning: the member's data in the uncompressed tar.

  ```json
  {"blake3":"26e7…e5ad","pack":"9f3a…1c02","offset":1049600,"length":123,
   "frame_offset":402112,"frame_length":381903,"frame_start":1048576}
  ```

  `frame_offset` and `frame_length` are the frame's compressed byte range in
  the pack; `frame_start` is where the frame's bytes begin in the uncompressed
  tar. The member's data is at `offset - frame_start` in the decompressed frame.
- **Schema:** a forward migration rebuilds `pack_members` with
  `frame_offset`, `frame_length` and `frame_start` as `NOT NULL` columns.
  Nothing records packs yet, so no rows are carried forward.

**Reading:**

- The transport gains a ranged read: `GetRange(ctx, name, offset, length)`.
  Local disks and sftp read at an offset; the S3 transport will send a range
  request.
- On an encrypted pack, age's `DecryptReaderAt` reads the header and the final
  chunk, then only the 64 KiB chunks that cover the frame.
- **Restore chooses per pack:** ranged reads of the wanted frames (adjacent ones
  merged) when they add up to less than half the pack's compressed size, one
  end-to-end stream otherwise.
- **Objects** are stored whole, so an encrypted object is already seekable
  through `DecryptReaderAt`.

**Cost:** each frame starts compressing from scratch, so small files compress
somewhat worse. The testbed benchmark measures the ratio on `pics` and `trip`
against today's single frame. If the loss is material, the frame target grows;
it is a constant, not a config key.

On sftp, restoring one photo reads about a megabyte instead of up to 512 MiB.

## 7. Restore and recover

- **Restore** decrypts with the data identities in the store's
  `.squirrel-keys`, which the agent identity opens. `--identity <file|->`
  supplies another key to open it, typically the recovery kit on a rebuilt
  machine before `keygen --agent`. A key is never accepted as a command-line
  argument.
- **`recover --from`** needs an identity to open `.squirrel-keys`; the data
  identities inside open the snapshot. On a rebuilt machine that identity is
  the kit, given through `--identity`. It takes the root's copy of
  `.squirrel-keys`, or a volume directory's, and records it in the rebuilt
  store. When a destination has lost both, `recover --from` another
  destination brings its copy back inside that snapshot, and the next push
  writes it back.
- **Recovery without squirrel** ([formats](../docs/src/content/docs/reference/formats.md)
  is rewritten):
  1. `age -d -i kit.txt .squirrel-keys > keys.txt`. `keys.txt` opens every
     other file, and its `# naming-key` line holds the naming key.
  2. Derive the volume directory's name with keyed BLAKE3 (formats shows it in
     Python; `b3sum --keyed` computes the same), replay its segments (each
     decrypted with `age -d -i keys.txt`), and resolve a path to its BLAKE3.
  3. Derive the object's name and run
     `age -d -i keys.txt objects/<name> | head -c <size_bytes> > file`.
     For a packed file: `age -d -i keys.txt packs/<name> | zstd -d | tar -xO <blake3>`.
  4. The recovered bytes hash back to the BLAKE3 (`b3sum`), so recovery checks
     itself.

## 8. Configuration and dispatch

- **`crypt`** takes `identity` (a secret), `recovery` (an `age1pq1…`
  string, which is no secret, so a literal) and `recovery_drill_every` (a
  duration, default `720h`, at most `8784h`). Allowed on `local` and `sftp` with
  `layout = "packed"`. Refused on a mirror, on kopia, and on s3, b2 and gcs
  until the S3 transport lands.
- **Secrets never sit in the config file.** Every secret field (the `crypt`
  identity, the sftp and kopia passwords, s3, b2 and gcs credentials, the
  agent token and peer bearer tokens) takes one of two forms, and config load
  refuses a literal, naming both:
  - `{ file = "…" }`: the file's content, without a trailing newline, is the
    secret. Config load refuses a file that isn't a regular file owned by the
    user running squirrel, that others can read or write, or that lies inside
    any volume's path. That last check is against squirrel's own
    configuration: a volume indexes everything under its path, so a key file
    inside one would be copied, in the clear, to every destination of that
    volume.
  - `{ env = "…" }`: the variable's value, as today.
- **rclone.conf,** which squirrel renders with resolved secrets beside the
  config file, gets the key file's checks until the S3 transport retires it.
- **`layout`** accepts `mirror` and `packed`. `pack_threshold = 0` is valid
  and stores every file as an object. The content-addressed handler, its
  constant and its tests go; the planner, the artifact stores and
  `remote_objects` stay, because packed objects use them.
- **`Destination.Native()` stops depending on crypt:** `local` and `sftp` are
  native with or without it. `rcloneArtifacts` never handles an encrypted
  destination.
- **rclone.conf** renders no crypt sections. The obscuring of crypt passwords
  and `CryptRemoteName` go away.
- **`hash_algo`** values valid only behind crypt (`crc32`, `xxh3`, `xxh128`)
  go away. On sftp, the server hash runs over ciphertext, and its allowed
  values stay `md5`, `sha1`, `sha256` and `blake3`.
- **The encrypted mirror's size-and-mtime comparison** and its shallow run
  recording go away with the encrypted mirror.

## 9. What we give up

- **rclone-readable encrypted destinations.** `rclone mount` or `rclone copy`
  of a crypt remote no longer decrypts anything. With keyed names, nothing was
  browsable anyway.
- **The one-command restore of an encrypted mirror.** Recovering an encrypted
  destination without squirrel follows the procedure above.
- **Password-only recovery.** The kit is a random key that must be stored; it
  can't be remembered. What we gain is that it can't be guessed.
- **Encrypted cloud destinations, until the S3 transport lands.** `s3archive`
  can't be encrypted in between.
- **Recovery without any copy of `.squirrel-keys`.** The data identities exist
  only there (section 2).
- **Revoking a leaked data generation.** A rekey keeps new files away from a
  leaked key, but files written before stay readable to whoever holds it and
  their ciphertext. Only re-encrypting them and deleting the old ciphertext
  would change that.
- **Proof of who wrote a destination, on a rebuilt machine.** age has no
  sender authentication. Someone who can write to the destination and knows
  the recovery recipient can replace `.squirrel-keys` and every file under it
  with an archive of their own, and the kit opens it. They read nothing of
  yours; the risk is restoring their files as yours. A machine with its store
  refuses the replaced file. The defence on a rebuilt machine is that the
  recipient stays unpublished (section 2).
- **A new naming key after a leak.** A rekey keeps it. Whoever read an old
  `.squirrel-keys` and can still list the destination can keep testing
  whether a file they already hold is stored there. They learn nothing else
  about files written after the rekey.
- **A symmetric level above 128 bits.** age's file key is 128 bits, fixed by
  the format. That is the lowest level still counted as safe against quantum
  computers, and below what ML-KEM-768 aims for.
- **Several machines pushing to one encrypted destination** (section 2).
- **About 1% of storage** for padding objects.

## 10. What the tests must cover

- **Format:** `.squirrel-keys` decrypts with the age library alone, using
  either held identity, and its plaintext works as an age identity file that
  opens every other file. Test vectors pin the naming derivation and the
  `.squirrel-keys` layout.
- **Recovery with the kit alone:** a full restore of a volume from each layout,
  using only the recovery identity and the destination.
- **Tampering:** a truncated artifact, a swapped object, a segment replayed
  under a newer run's name, and a `.squirrel-keys` copy that differs from the
  store's are each refused, not restored.
- **Recipient drift and rekey:** a configured pair that differs from the
  file's is refused, and the message carries fingerprints, never a recipient.
  `rekey` adds a generation, rewrites every copy and leaves an audit run;
  afterwards every earlier file, snapshots included, opens with the new agent
  identity and with the new kit. A rekey whose output lacks a generation or
  the naming key, or carries a third stanza, renames nothing. The store keeps
  every version. An interrupted rekey refuses pushes, naming the cause, until
  it runs again.
- **Copies:** a missing copy is written back from the store's; every index
  snapshot, on encrypted and unencrypted destinations alike, carries the keys
  only as ciphertext; a destination that lost every copy of its own gets them
  back through `recover --from` another destination.
- **One pushing machine:** a second machine's push to an encrypted
  destination is refused with a message that names the rule.
- **The in-line decrypt check:** an encryptor wired to a wrong data identity
  fails the landing before anything is renamed or recorded.
- **Evidence:** on sftp with a hash command, a staged artifact whose server
  hash disagrees with the one computed while sending is never renamed, and
  verify compares the server's re-hash with the recorded fingerprint.
- **Adoption:** foreign ciphertext at an artifact's name is adopted only when
  it decrypts with one of the data identities to the expected content,
  including one written before a rekey, and is never replaced.
- **Config:** crypt on a mirror, kopia, s3, b2 or gcs, a classic recipient, a
  missing recovery recipient, and `layout = "content-addressed"` are each
  refused at load. `pack_threshold = 0` stores every file as an object.
- **Secrets:** a literal in any secret field is refused at load; so is a key
  file that others can read, that another user owns, or that lies inside a
  volume's path, and an rclone.conf in the same position. `keygen` writes a
  key file that passes these checks.
- **Padding:** every object's stored size is its Padmé bucket plus the
  fixed age overhead, restore and the recovery procedure strip it, and a
  missing strip fails the BLAKE3 check.
- **The drill reminder:** a new destination shows it from its first push; it
  appears once three quarters of the cadence pass, on `status`, the TUI and
  push runs; a drill clears it; `recovery_drill_every` accepts `8784h` and
  refuses `"off"` and anything longer at config load; and one drill covers every destination sharing the kit.
- **The drill and offload:** the gate refuses content backed only by a
  destination whose current kit was never drilled or whose drill is overdue,
  on the pushing machine and through relayed evidence alike, where the credit
  lapses on time without another pull; a drill lifts it; any `rekey` brings
  it back.
- **Seekable packs:** a ranged restore equals a streamed restore member for
  member, and frame boundaries are reproducible. The crash and model suites
  from #217 run over encrypted destinations on both transports.

## 11. Documents to amend

In the pull request that implements this, each described as it then is:

- **Docs:** `layouts/encrypted.md` (rewritten), `reference/formats.md` (the
  naming key's source, `.squirrel-keys`, the recovery procedure, the placement
  map's frame fields), `reference/on-disk-layout.md`,
  `reference/configuration.md` (the `file` and `env` secret forms, and the
  refusal of literals), `configuration/config-file.md`,
  `reference/cli.md` (`keygen` and its `--agent`, `--recovery` and `--out`,
  `rekey`, `verify --recovery-kit`, `--identity`), `concepts/runs.md` (the
  drill's and rekey's run kinds), the agent and peer-sync guides (token
  forms),
  the content-addressed page and its sidebar entry removed, every page and
  design document that names that layout, the packed, mirror and kopia layout
  pages, the verification, restore, syncing, recovery and offloading guides,
  `configuration/destinations.md`, `configuration/index-snapshots.md`,
  `index.mdx`, and `README.md`.
- **Design:** `reference-setup.md` (cloudbox's row as encrypted packed on a
  server that runs only hash commands, the topology arrows, the disclosure
  paragraph, cloudbox joining the gate-eligible targets, and s3archive waiting
  for the S3 transport to be encrypted), `testbed.md`, and this document's
  status. `ux-principles.md` §1 already records the drill's exception and
  its hold on offload credit, in the pull request that proposes this design.
- **Audit documents:** SAFETY-AUDIT D2 closed, and the crypt remarks in its
  summary and in D1; friction-log F12, F21 and F31 annotated.

## 12. Order of work

One branch, one draft pull request, sessions in order:

1. **Keys, `.squirrel-keys` and the native encryption layer.** It starts by
   retiring the content-addressed layout, so the rest of the work targets one
   content layout. Then the `file` and `env` secret forms and the refusal of
   literals, the `crypt` block, `keygen`, `.squirrel-keys` and its
   copies in the store and every volume directory, recipient pinning, the
   encryption layer with object padding in `transportArtifacts`, and the
   evidence rows for `local` and `sftp`. The shared content-addressed and
   packed test fixtures are encrypted sftp destinations behind the fake rclone
   shim today (about 80 uses); they become packed fixtures on the native
   transports first, so every later step tests the real path.
2. **rclone crypt removed, restore, recover and rekey.** Removal of rclone
   crypt and the refusal of encrypted s3, b2 and gcs, restore and recover with
   `--identity`, `rekey` with its generations, and the recovery procedure in
   formats.md.
3. **Seekable packs.** The frame writer, the placement map fields and the
   migration, `GetRange` on `local` and `sftp`, and the restore strategy.
4. **Drill, hardening and wrap-up.** `verify --recovery-kit`, the drill's
   hold on offload credit (locally and in durability pulls), the tampering
   suite, the docs framing review, reference-setup.md, the testbed walk, and the
   benchmark (encryption throughput and the compression ratio of framed packs).

## 13. Decisions and open questions

Decided on 2026-09-26:

1. **Crypt only on the packed layout.** Encrypted mirrors are refused;
   `cloudbox` becomes packed. Over sftp with real latency, many small files
   push several times slower than their bytes justify, and packs also hide the
   sizes and count of small files.
2. **The age format,** not byte-compatible with rclone crypt.
3. **Post-quantum hybrid recipients only** (`mlkem768x25519`).
4. **Two recipients from the start, both required:** the agent identity and
   the recovery recipient. Since decision 11, they encrypt `.squirrel-keys`;
   since decision 16, nothing else.
5. **The agent holds its identity.** Verification runs on ciphertext;
   decryption is for the write-time check, adoption, restore and recovery.
6. **A random naming key,** stored on the destination and encrypted to both
   recipients. Since decision 11, it lives in `.squirrel-keys`.
7. **Seekable packs** are part of this redesign.
8. **The recovery drill is asked for monthly,** as a warning on routine
   surfaces. Its per-destination opt-out went with decision 19. It is the one
   exception to "no routine act by hand", recorded in ux-principles.md.
   Decision 15 makes a current drill a condition of offload credit.
9. **Objects are padded with Padmé,** always, for about 1% of storage.
10. **The content-addressed layout is retired.** It was packed with
    `pack_threshold = 0`; one content layout halves the work of every session,
    and nothing is in production to migrate. What it gave up: one-command
    recovery per file (now `head -c` on an object, or a pack extraction), and
    a future retention policy that deletes objects instead of rewriting packs.

Decided on 2026-09-28:

11. **A per-destination data identity.** Artifacts are encrypted to a random
    data identity kept in `.squirrel-keys`, which the agent identity and the
    recovery kit open. A rekey rewrites `.squirrel-keys` and starts a new
    generation; no artifact is rewritten. The agent's write-time check covers
    every artifact's only stanza, and the drill covers the kit's way in.
12. **Crypt only on `local` and `sftp`** until the S3 transport lands.
    Encrypted s3, b2 and gcs destinations are refused, and rclone moves no
    ciphertext.
13. **cloudbox is verified by its server's `sha256sum`,** at landing and on
    every verify pass. A `presence+size` landing never gates offload.

Decided on 2026-09-29:

14. **No secret in the config file.** Every secret field takes
    `{ file = … }` or `{ env = … }`; a literal is refused. A key file must be
    private to the user running squirrel and lie outside every volume's path.
    `keygen` writes the agent identity to such a file.
15. **A current drill is a condition of offload credit.** A destination
    earns offload credit only while its current kit has been drilled within
    `recovery_drill_every`: never from the first push until the first drill,
    and again once a drill is overdue. The reminder starts at three quarters
    of the cadence, so a timely drill never stalls an offload. Pushes, verify
    and restore never wait for a drill.

Decided on 2026-12-11, after a review of this proposal:

16. **Index snapshots are encrypted to the data identity,** like every other
    file. A snapshot written before a rekey then opens with the new keys, and
    `.squirrel-keys` is the only file encrypted to the keys you hold.
17. **No sender authentication.** age has none, and squirrel adds none. The
    recovery recipient stays unpublished, and section 9 records what a
    rebuilt machine can't check.
18. **A rekey checks its output, and the store keeps every version** of
    `.squirrel-keys`. Every rekey makes the drill due at once.
19. **The drill and the kit confirmation have no off switch.**
    `recovery_drill_every = "off"` and `keygen --no-confirm` are gone: a
    safety property is always on.

Decided on 2026-12-24:

20. **`recovery_drill_every` is at most 366 days** (`8784h`), so a yearly
    drill is the rarest one squirrel accepts.
21. **One naming key per destination,** kept through every rekey. A key per
    generation would end what section 9 gives up after a leak, but recovery
    without squirrel would have to try each generation's key for a name.

Open: nothing. Settled along the way:

1. ~~**Rewrapping existing artifacts** after a rekey.~~ Decided on 2026-09-28:
   decision 11 makes it unnecessary, since a rekey rewrites only
   `.squirrel-keys`.
