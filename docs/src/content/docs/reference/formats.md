---
title: Manifest & pack formats
description: The JSONL manifest segment and placement map formats used by packed destinations, plus how to recover data without squirrel.
---

A [packed](/squirrel/layouts/packed/) destination records its path→content
mapping in simple, append-only JSONL files. The formats are deliberately simple
enough to recover data **without squirrel** — see below.

## Manifest segment format

Each `<volume>/index/run-<id>` segment is JSONL — one JSON object per line, lines
sorted by `(path, status)`:

```json
{"path":"2024/cat.jpg","blake3":"26e7…e5ad","status":"present","size_bytes":123,"mtime_ns":1712345678901234567}
```

| Field | Meaning |
|---|---|
| `path` | Volume-relative path. |
| `blake3` | 64-char lowercase hex BLAKE3-256 of the file content; the bytes are at `objects/<blake3>`, or inside a pack. |
| `status` | `present`, `superseded`, `missing`, or `offloaded`. |
| `size_bytes` | File size as indexed. |
| `mtime_ns` | Modification time (nanoseconds) as indexed. |

A [mirror](/squirrel/layouts/mirror/) writes the same format as its receipt, at
`<volume>/.squirrel-index/run-<id>`; there the bytes of a `present` path are at
the path itself.

### Replaying segments

A path can come back in a later segment without having changed, when the push
before may have missed it.

Process segments in **ascending run id**; each line with status `present`,
`missing`, or `offloaded` sets that path's current `(content, status)` — last
write wins per path.

- `superseded` lines are **history only** (the outgoing content of a path that
  changed) and update no mapping.
- `missing` paths are known-but-lost at the origin — the content may still exist
  from an earlier upload.

A full recovery is: replay every segment, then fetch the content of each
`present`/`offloaded` path.

## Placement map format

Each `packs/map-<run>` is JSONL — one JSON object for a content in a pack, grouped
by pack and in each pack's member order. A run's map lists:

- every content its segment names as `present` that the destination holds in a
  pack, whichever run packed it, and
- every content of each pack that a run packed and no successful sync of that
  run's volume has followed: the run's own packs, and those of earlier runs that
  failed.

So a content can have a line in many maps.

```json
{"blake3":"26e7…e5ad","pack":"9f3a…1c02","offset":512,"length":123}
```

| Field | Meaning |
|---|---|
| `blake3` | 64-char lowercase hex BLAKE3-256 of the file content. |
| `pack` | The pack key; the bytes are at `packs/<pack>`. |
| `offset` | Byte offset of the content inside the pack's **uncompressed** tar. |
| `length` | Byte length of the content inside the pack's uncompressed tar. |

## Encrypted destinations

An [encrypted](/squirrel/layouts/encrypted/) destination holds the same files,
each one as a binary [age](https://c2sp.org/age) file encrypted to one
post-quantum key, under keyed names. An object is followed by zero bytes inside
the age file, up to the size the Padmé rule gives it; the manifest and the index
hold its real size.

```
naming_key      = BLAKE3_derive_key("squirrel destination artifact naming v2", first key)
name(domain, x) = hex(BLAKE3_keyed(naming_key, domain || 0x00 || x))
```

`first key` is the first secret key in the key file, as age prints it:
`AGE-SECRET-KEY-PQ-1…` in upper case, without white space. `x` is the 32 bytes
of a hash, or the volume's name:

| File | Name |
|---|---|
| Object | `objects/name("object", blake3)` |
| Pack | `packs/name("pack", pack key)` |
| Volume directory | `name("volume", volume name)/` |
| Placement map | `packs/map-<run>`, as on a clear destination |

The root also holds `.squirrel-naming`, encrypted like every file:

```json
{"naming":"keyed-blake3-v2","check":"<name(\"marker\", \"\")>"}
```

It opens only with the key file that wrote it, and `check` pins the first key.

[Getting files back without squirrel](/squirrel/layouts/encrypted/#getting-files-back-without-squirrel)
walks through an encrypted recovery.

## Disaster recovery without squirrel

This is for a clear destination. The path→hash mapping comes from the manifest
segments; the packs add hash→bytes.
You need the destination's files, `zstd` and `tar`. To recover one file:

1. **Replay** the volume's `index/run-*` segments to resolve a path to its
   `blake3` (as above).
2. **Locate** that hash in the newest `packs/map-*` that lists it (the highest run
   number) to get its `pack`; an older map can name a pack that is gone. A hash
   with no map entry is an object of its own: the file is `objects/<blake3>`, byte
   for byte, and you are done. If the pack the map names is gone, the file is
   `objects/<blake3>` too.
3. **Extract** it from the pack, where the member is named by its hash:

   ```sh
   zstd -dc packs/<pack> | tar -xO <blake3> > recovered
   ```

On an sftp server, download the files first, with any SFTP client:

```sh
sftp backup@offsite.example:/data/squirrel/packs/<pack> .
```

The recovered bytes hash back to `<blake3>` (`b3sum recovered` prints it), so
recovery is **self-checking**.
