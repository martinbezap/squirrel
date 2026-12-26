---
title: Upgrading from an older version
description: Move from a squirrel that used rclone to this one without losing track of a file.
---

This page is for a squirrel from before 26 September 2026, which copied your
folders with `rclone`. You likely have one when an `rclone.conf` file lies next
to your `config.toml`, or when `squirrel version` is an unknown command.

This version writes destinations in its own way, so it copies your files to them
again. The old copies stay as they are until you delete them.

## Make room first

- **For every mirror**, on its disk or server: room for a second full copy.
- **On this computer:** room for the files you freed with
  [`squirrel offload`](/squirrel/guides/offloading/). You bring them back once.

The old mirror folders also hold old versions and deleted files. The new copy
won't have them.

## Steps

`<folder>` is a volume of your config, `<name>` a destination. With more than one
machine, read [that section](#with-more-than-one-machine) first.

1. **Stop the agent**, and keep your service manager from starting it again. An
   old agent that keeps running writes into the new copy, and you then have to
   start that destination over.

2. **Keep the old program and index.** Copy the program somewhere else before
   you install the new one. This version copies the old index to `backups/` next
   to it, as `pre-migration-…`, before it changes it.

3. **With a destination of type `s3`, `b2` or `gcs`, or with a `crypt` block:**
   this version can't read it. If you freed files, bring them back now, with the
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

4. **Install this version** and change the config until
   [`squirrel config check`](/squirrel/reference/cli/#squirrel-config-check) is
   clean. Keep each `root` as it is.

   | The config has | Change it to |
   |---|---|
   | an `sftp` destination without `encrypted` | add `encrypted = false` |
   | `hash_algo` on an `sftp` mirror | remove it |
   | `layout = "content-addressed"` | `layout = "packed"`, same `root` |
   | a `crypt` block, or type `s3`, `b2` or `gcs` | take the destination out, also from `sync_to` and `offload_requires`, unless it is now the copy from step 3 |
   | `path` in a `[nodes.…]` block | remove it |
   | a kopia or `sftp` mirror destination in `offload_requires` | take it out of that list; it stays in `sync_to` |

   Before you remove a `crypt` block, save its passwords and the values of the
   environment variables it names. Keep them, and `rclone.conf`, as long as you
   keep the files stored there: those open only with them.

5. **Reset every destination**, kopia included:

   ```sh
   squirrel destination reset <name> --yes
   ```

   This forgets what the index records about the old copy. It refuses while
   files you freed may be there, names them, and says how to bring them back. Do
   that, then run the reset again. For kopia, see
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

   `status` shows amber or red before this step. After it, every folder reads
   green.

8. **Test a restore** into an empty scratch folder:

   ```sh
   squirrel restore <folder> --from <name> --to <empty folder>
   ```

9. **Start the agent** with this version. When the test restore worked and you
   no longer need the old versions and deleted files, delete the old mirror
   folders. A store that is now `packed` is still in use: delete nothing in it.

## With more than one machine

- Update every machine before they sync with each other. A machine on this
  version and one on an older version don't exchange files.
- Where machines share a destination `root`, do steps 1 to 5 on each of them
  before you rename anything in it.
- Free files with `offload` only after every machine has synced.

## If this computer is lost on the way

`squirrel recover --from <name> --execute` takes the index copy that the old
version left on a destination and brings it up to date. It needs the config from
step 4. Then go on with step 5.
