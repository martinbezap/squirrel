---
title: Upgrading from an older version
description: Move from a squirrel that used rclone to this one without losing track of a file.
---

After any upgrade, give every machine the same version and restart each agent
before you restore anything. Older versions took the `~` of `root = "~/backup"`
as a folder name, and such a `local` destination is now refused. Move
`./~/backup`, in the directory squirrel ran from, to `~/backup` (type the `./`, as
a bare `~` is your home), then run `squirrel verify` and `squirrel sync`.

## Settings that are gone

`squirrel config check` names each one a config still has. Delete the line:

| Setting | What holds now |
|---|---|
| `enabled` and `cloud` in `[backups]` | a copy of the index is kept after every sync, here and on every destination. With `cloud = false` before, the destinations that aren't encrypted now get your paths in clear |
| `dedup_strategy` of a node | a node always copies a file it already has under another name, instead of receiving it again |
| `pack_threshold` of a destination | files under 4 MiB are packed. Files already on a destination stay where they are |
| `zstd_level` of a destination | packs are compressed at level 3 |
| `hash_algo` of a destination | an sftp server checks encrypted files with `sha256sum`. Files an older version fingerprinted with `md5`, `sha1` or `blake3` count as before, but `verify` can't confirm them again and leaves them `unchecked` |

## From a squirrel that used rclone

The rest of this page is for a squirrel from before 24 December 2026, the day
`rclone` left.
You likely have one when an `rclone.conf` file lies next to your `config.toml`.
From 26 September 2026 on, squirrel already wrote mirrors itself: with mirrors
only, such a version needs just steps 1 to 4, then `squirrel sync`.

An older one, or one whose date you don't know, needs every step, which copies
your files to the destinations again. The old copies stay as they are until you
delete them.

## Make room first

- **For every mirror**, on its disk or server: room for a second full copy.
- **On this computer:** room for your offloaded files, the ones
  [`squirrel offload`](/squirrel/guides/offloading/) removed here to free up
  space. You bring them back once.

The old mirror folders also hold old versions and deleted files. The new copy
won't have them.

## Steps

`<folder>` is a volume of your config, `<name>` a destination. With more than one
machine, read [that section](#with-more-than-one-machine) first.

1. **Stop the agent**, and keep your service manager from starting it again. An
   old agent that keeps running writes into the new copy, and you then have to
   start that destination over.

2. **Keep the old program, config and index.** Copy the program somewhere else
   before you install the new one. Put a copy of `config.toml` and of the key
   files it names on another disk. This version copies the old index to
   `backups/` next to it, as `pre-migration-…`, before it changes it.

3. **With a destination of type `s3`, `b2` or `gcs`, or with a `crypt` block:**
   this version can't read it. If you offloaded files, bring them back now, with the
   old program, for each folder that syncs there:

   ```sh
   squirrel index <folder>
   squirrel restore <folder> --from <name> --in-place
   squirrel index <folder>
   ```

   The old program may say that it can't restore the `content-addressed` layout.
   Then copy the whole destination to a disk with `rclone`:

   ```sh
   rclone --config ~/.squirrel/rclone.conf copy <name>:<root> <new folder>
   rclone --config ~/.squirrel/rclone.conf copy <name>-crypt: <new folder>   # with a crypt block
   ```

   In step 4, declare that folder under the same name, with `type = "local"` and
   `layout = "packed"`.

4. **[Install this version](/squirrel/start/install/)** and change the config
   until
   [`squirrel config check`](/squirrel/reference/cli/#squirrel-config-check) is
   clean. Leave each `root` as it is until step 6: step 5 reads the old copy
   there.

   | The config has | Change it to |
   |---|---|
   | an `sftp` destination without `encrypted` | add `encrypted = false` |
   | `hash_algo` | remove it |
   | `layout = "content-addressed"` | `layout = "packed"`, same `root` |
   | a `crypt` block, or type `s3`, `b2` or `gcs` | take the destination out, also from `sync_to` and `offload_requires`, unless it is now the copy from step 3 |
   | `path` in a `[nodes.…]` block | remove it |
   | a kopia or `sftp` mirror destination in `offload_requires` | take it out of that list; it stays in `sync_to` |

   With a destination out of `offload_requires`, `offload` asks for one proven
   copy less. To keep two, add another destination that can prove files before
   you free anything.

   Before you remove a `crypt` block, save its passwords and the values of the
   environment variables it names. Keep them, and `rclone.conf`, as long as you
   keep the files stored there: those open only with them.

5. **Reset every destination**, kopia included:

   ```sh
   squirrel destination reset <name> --yes
   ```

   This forgets what the index records about the old copy. It refuses while
   files you offloaded may be there, names them, and says how to bring them back. Do
   that, then run the reset again. A file you have brought back and indexed
   isn't named by the reset of the next destination. For kopia, see
   [Bringing files back](/squirrel/layouts/kopia/#bringing-files-back).

6. **Give each mirror an empty folder.** Point its `root` at a new one, or
   rename the old folder and make an empty one in its place, on an `sftp` server
   too. Delete nothing yet. Leave `packed` and kopia destinations as they are.

7. **Index and sync:**

   ```sh
   squirrel index <folder>      # every folder
   squirrel sync --init
   squirrel status
   ```

   After this step, every folder reads green.

8. **Test a restore from every destination**, each into an empty scratch folder:

   ```sh
   squirrel restore <folder> --from <name> --to <empty folder>
   ```

   It should end with `status=success` and `errors=0`, and the files there
   should open. For kopia, restore with
   [kopia itself](/squirrel/layouts/kopia/#bringing-files-back).

9. **Start the agent** with this version. The files you had offloaded are on this
   computer again: once `status` is green, free that room with
   [`squirrel offload`](/squirrel/guides/offloading/). When the test restores
   worked and you no longer need the old versions and deleted files, delete the
   old mirror folders. A store that is now `packed` is still in use: delete
   nothing in it.

## With more than one machine

- Update every machine before they sync with each other. A machine on this
  version and one on an older version don't exchange files.
- Where machines share a destination `root`, do steps 1 to 5 on each of them
  before you rename anything in it.
- Free files with `offload` only after every machine has synced.

## If this computer is lost on the way

`squirrel recover --from <name> --execute` takes the index copy that the old
version left on a destination and brings it up to date. It brings back what the
last sync copied, so newer files are gone and later changes are lost.

It needs the config from step 4. `squirrel config check` reports each folder as
missing until `recover` has filled it, which is expected. Then go on with step 5,
not with the `verify` and `sync` that the plan of `recover` names.
