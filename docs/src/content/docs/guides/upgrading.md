---
title: Upgrading from an older version
description: Move from a squirrel that used rclone to this one without losing track of a file.
---

After any upgrade, give every machine the same version and restart each agent
before you restore anything. For a setting or a command that is now refused, see
[Settings that are gone](#settings-that-are-gone) and
[Parts that are gone](#parts-that-are-gone). Older versions took the `~` of `root = "~/backup"`
as a folder name, and such a `local` destination is now refused. Move
`./~/backup`, in the directory squirrel ran from, to `~/backup` (type the `./`, as
a bare `~` is your home), then run `squirrel verify` and `squirrel sync`.

An `sftp` mirror written by an older version has no fingerprint on its copies.
The first `squirrel verify` of it, yours or the agent's, downloads every copy
once and [proves it without a new upload](/squirrel/guides/verification/#a-mirror-on-sftp).

## Before you update

If your machines sync with each other, do this while they still run the old version:

1. End every open conflict: run `squirrel conflicts` on each machine, and
   `squirrel conflicts resolve <volume> <path>` for each line. The new version has
   neither command and forgets which paths were blocked.
2. Run `squirrel index` and `squirrel sync` on every machine until each sync ends
   `success`. An edit that no sync has carried before the update can end up beside the
   other version, as [`<name> (edited on <machine>, <date>)`](/squirrel/guides/peer-sync/#the-same-file-edited-on-two-machines).

Then update all machines before any of them syncs again. From then on a file you delete
on one machine is [deleted on all of them](/squirrel/guides/peer-sync/#deleted-files). A
file deleted before the update stays on the machines that still have it.

Each machine that receives syncs needs a `mode` for each folder they sync, as in
`mode = "mutable"`: there is no default, and a sync of a folder without one is refused.
See [archive and mutable folders](/squirrel/guides/peer-sync/#archive-and-mutable-folders).

The versions which lost earlier conflicts stay in `.squirrel-conflicts/` in the volume's
folder, mostly on the hub. Squirrel doesn't change them, sync them or list them in a
command. Copy what you need out of there, and leave the folder: a file that another
machine offloaded can have its only copy in it.

## Settings that are gone

`squirrel config check` names each one a config still has. Delete the line:

| Setting | What holds now |
|---|---|
| `enabled` and `cloud` in `[backups]` | a copy of the index is kept after every sync, here and on every destination. With `cloud = false` before, the destinations that aren't encrypted now get your paths in clear |
| `dedup_strategy` of a node | a node always copies a file it already has under another name, instead of receiving it again |
| `pack_threshold` of a destination | files under 4 MiB are packed. Files already on a destination stay where they are |
| `zstd_level` of a destination | packs are compressed at level 3 |
| `hash_algo` of a destination | an sftp server checks files with `sha256sum`. For files an older version checked with another hash, see [below](#a-checksum-squirrel-no-longer-computes) |

## A checksum squirrel no longer computes

With `hash_algo`, an older version could check an `sftp` destination with `md5`,
`sha1` or `blake3`. Squirrel now asks a server for `sha256` only, so it can't
tell whether a file recorded with one of the others is still whole. After the
upgrade, run `squirrel verify <destination>`. It counts those files and takes the
verified mark off them. That is no sign of damage and raises no alarm, but
[offload](/squirrel/guides/offloading/) keeps those files on your disk and
`status` shows `DURABLE no` until they are proven again. Until that pass has run,
`offload` still takes them as proven.

A sync alone doesn't bring the proof back. Stop the agent, have squirrel forget
what it recorded about the destination, and sync every volume that goes there:

```sh
squirrel destination reset <destination> --yes
squirrel sync <volume>
squirrel verify <destination>
```

- The reset refuses while files you offloaded have no proven copy elsewhere, and
  prints the commands that restore them. Run those first. A file that doesn't
  come back is damaged there: look for it elsewhere before you give it up with
  `--forget-offloaded`.
- The sync reads what is already there, on `sftp` by downloading it, and keeps
  each file that opens to the right content. Small files can go into new packs.
  The old packs stay, so leave room for both.
- If the sync says a file is at its name already and can't be opened, that file
  is damaged. Move it out of the destination's folder and sync again.
- The reset forgets the older versions of your files. Their bytes stay at the
  destination, but squirrel no longer records or checks them.

## `format` in place of `layout` and `encrypted`

Every `local` and `sftp` destination now names one
[`format`](/squirrel/configuration/destinations/#format). Keep the `root`, and
write:

| The destination had | Write |
|---|---|
| no `layout` or `layout = "mirror"`, with no `encrypted` or `encrypted = false` | `format = "mirror"` |
| `layout = "packed"` and `encrypted = true` | `format = "encrypted"` |
| `layout = "packed"` without encryption | see [below](#a-packed-destination-that-isnt-encrypted) |

A mirror and an encrypted destination stay as they are: nothing is uploaded
again, and what `offload` trusted there it still trusts.

## A packed destination that isn't encrypted

This version neither reads nor writes it. Declared with either `format`, its root
takes no sync, and `offload` frees nothing on the strength of it. The refused sync
is worded for other cases: don't reset the destination. Move off it in this order,
and do step 1 with the version you have been using:

1. Bring back the files you offloaded to it, for each folder that syncs there:

   ```sh
   squirrel index <folder>
   squirrel restore <folder> --from <name> --in-place
   squirrel index <folder>
   ```

2. Install this version. In the config, take the destination out, also from
   `sync_to` and `offload_requires`. Declare a new one under a **new name**, with
   an empty folder of its own and a `format`, and put it where the old one was.
3. `squirrel sync <folder> --to <new name> --init`, then
   `squirrel verify <new name>`.
4. Once `status` is green and a test restore worked, delete the old folder.

Without the older version, [take the files out by hand](#reading-a-packed-folder-by-hand).

## Parts that are gone

Squirrel dropped these. A config or a command that still names one is refused,
with what to do instead.

- **The desktop app** (`squirrel-desktop`, with its menu bar and browser
  versions). Use [`squirrel tui`](/squirrel/guides/tui/) to look, and the command
  line for the rest. Delete the old program yourself.
- **Hooks**: the `[volumes.<name>.hook]` section and `squirrel hooks`. Start your
  other tool from a timer of its own, such as cron or a systemd timer, and have
  something tell you when it fails: `squirrel status` doesn't see it. The index
  keeps the old hook records.
- **`squirrel audit`**, with `[agent] scan_interval` and `scan_strategy`.
  `squirrel index` reads a folder as `audit --deep` did, with `--shallow` as
  `audit` did, and [`squirrel db check`](/squirrel/reference/cli/#squirrel-db-check)
  does what `audit --folders` did. `squirrel index` takes one folder name, where
  `squirrel audit` without a name went through all of them. In the agent,
  [`full_index_every`](/squirrel/guides/indexing/#reading-every-file-on-a-schedule)
  reads every file on a schedule, and `index_every` on a folder looks for changes
  by size and time. The index keeps the old audit runs.
- **`squirrel peer-sync history`** and **`peer-sync pull-durability`**.
  [`squirrel runs`](/squirrel/reference/cli/#squirrel-runs) lists every sync with
  its time and result. The agent asks other machines what they hold by itself,
  after each sync to them and every `pull_durability_every`. Nothing lowers a
  record any more, so `--allow-rewind` has no replacement: it never counted for
  `offload`.
- **`squirrel recover`**. [`squirrel restore --whole-computer`](/squirrel/guides/disasters/)
  does the same, with the same flags and checks.
- **`squirrel conflicts`** and **`conflicts resolve`**. A file that was edited on two
  machines no longer blocks its path: both versions stay
  [side by side](/squirrel/guides/peer-sync/#the-same-file-edited-on-two-machines). See
  [Before you update](#before-you-update).
- **Windows builds.** Squirrel runs on Linux and macOS.
- **Kopia destinations** (`type = "kopia"`). Take the destination out, also
  from `sync_to` and `offload_requires`, and run Kopia yourself:
  [Kopia](#kopia).

### Kopia

Squirrel no longer runs [Kopia](https://kopia.io). Your repository stays as it
is. To keep backing up to it, run Kopia from a timer of your own. The file
`kopia-<name>.config` next to your `config.toml` still connects to it, and the
password is the one the destination had:

```sh
export KOPIA_PASSWORD='…'
kopia --config-file ~/.squirrel/kopia-<name>.config snapshot create <folder path>
kopia --config-file ~/.squirrel/kopia-<name>.config snapshot verify --verify-files-percent=10
```

Have something tell you when the timer fails: `squirrel status` doesn't see it.

**Offloaded files.** Kopia removes old snapshots by its own rules, and with them
files you offloaded, removed here to free up space.
[`squirrel tombstone <folder>`](/squirrel/reference/cli/#squirrel-tombstone)
lists the offloaded files without a proven copy. Bring back those the repository
holds, from a snapshot taken before you offloaded them, then run
`squirrel index <folder>`:

```sh
kopia --config-file ~/.squirrel/kopia-<name>.config snapshot list --all
kopia --config-file ~/.squirrel/kopia-<name>.config ls <snapshot id>
kopia --config-file ~/.squirrel/kopia-<name>.config snapshot restore <snapshot id>/<file> <where to put it>
```

The snapshot id is the value starting with `k` in the list. On a machine without
the config file, connect first with
`kopia --config-file <new file> repository connect filesystem --path <root> --no-persist-credentials`.

**Old records** stay in the index, and its runs still show. They never free a
file. A new destination under the old name can find the old record in its way:
`offload` then names the evidence `kopia-verify`. Declare the destination under
a new name with an empty root instead, sync each folder there with `--init`, and
put the new name in `offload_requires`.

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

3. **With a destination of type `s3`, `b2` or `gcs`, with a `crypt` block, or in
   the `packed` or `content-addressed` layout:** this version can't read it. If
   you offloaded files, bring them back now, with the old program, for each folder
   that syncs there:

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

   Then [take the files out of that copy by hand](#reading-a-packed-folder-by-hand).

4. **[Install this version](/squirrel/start/install/)** and change the config
   until
   [`squirrel config check`](/squirrel/reference/cli/#squirrel-config-check) is
   clean. Leave each `root` as it is until step 6: step 5 reads the old copy
   there.

   | The config has | Change it to |
   |---|---|
   | a mirror, with or without `layout = "mirror"` or `encrypted = false` | `format = "mirror"` in their place |
   | `hash_algo` | remove it |
   | a `crypt` block, type `s3`, `b2` or `gcs`, or `layout = "packed"` or `"content-addressed"` | take the destination out, also from `sync_to` and `offload_requires` |
   | `path` in a `[nodes.…]` block | remove it |
   | a destination of type `kopia` | take it out, also from `sync_to` and `offload_requires`; see [Kopia](#kopia) |

   With a destination out of `offload_requires`, `offload` asks for one proven
   copy less. To keep two, add another destination that can prove files before
   you free anything.

   Before you remove a `crypt` block, save its passwords and the values of the
   environment variables it names. Keep them, and `rclone.conf`, as long as you
   keep the files stored there: those open only with them.

5. **Reset every destination** the config still names:

   ```sh
   squirrel destination reset <name> --yes
   ```

   This forgets what the index records about the old copy. It refuses while
   files you offloaded may be there, names them, and says how to bring them back. Do
   that, then run the reset again. A file you have brought back and indexed
   isn't named by the reset of the next destination.

6. **Give each mirror an empty folder.** Point its `root` at a new one, or
   rename the old folder and make an empty one in its place, on an `sftp` server
   too. Delete nothing yet.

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
   should open.

9. **Start the agent** with this version. The files you had offloaded are on this
   computer again: once `status` is green, free that room with
   [`squirrel offload`](/squirrel/guides/offloading/). When the test restores
   worked and you no longer need the old versions and deleted files, delete the
   old mirror folders.

## With more than one machine

- Update every machine before they sync with each other. A machine on this
  version and one on an older version don't exchange files.
- Where machines share a destination `root`, do steps 1 to 5 on each of them
  before you rename anything in it.
- Free files with `offload` only after every machine has synced.

## If this computer is lost on the way

`squirrel restore --whole-computer --from <name> --execute` takes the index copy that the old
version left on a destination and brings it up to date. It brings back what the
last sync copied, so newer files are gone and later changes are lost.

It needs the config from step 4. `squirrel config check` reports each folder as
missing until the restore has filled it, which is expected. Then go on with step 5,
not with the `verify` and `sync` that the plan of the restore names.

## Reading a packed folder by hand

This is for files that older versions stored in the clear, in the `packed` or
`content-addressed` layout. You need the folder's files, `zstd` and `tar`. To
recover one file:

1. **Replay** the volume's `<volume>/index/run-*` files, in run order, to resolve
   a path to its `blake3`: each line is a
   [path change](/squirrel/reference/formats/#manifest-segment-format).
2. **Locate** that hash in the newest `packs/map-*` that lists it (the highest run
   number) to get its `pack`. A hash that no map lists is an object of its own:
   the file is `objects/<blake3>`, byte for byte, and you are done. The same
   holds when the pack a map names is gone.
3. **Extract** it from the pack, where it is named by its hash:

   ```sh
   zstd -dc packs/<pack> | tar -xO <blake3> > recovered
   ```

`b3sum recovered` prints `<blake3>` when the file is right.
