---
title: Kopia
description: A kopia destination pushes a volume into a local kopia repository — a second, independently-verifiable backup format on another disk.
---

A `kopia` destination pushes a volume into a local [kopia](https://kopia.io)
repository — useful as a second, independently verifiable backup format on
another disk. The repository is encrypted. It needs the `kopia` binary on your
`PATH`.

```toml
[destinations.mirror]
type     = "kopia"
root     = "/mnt/backup/kopia-repo"      # repository path
password = { env = "KOPIA_REPO_PASSWORD" }

[volumes.pictures]
path    = "~/Pictures"
sync_to = ["nas", "mirror"]
```

Squirrel drives the kopia binary as a child process and owns its command line:
each sync connects to the repository at `root`, runs
`kopia snapshot create` on the volume path, then `kopia snapshot verify` on the
new snapshot. The repository password is passed to kopia via its **environment,
never on the command line**, and the per-destination kopia config file lives next
to squirrel's own config — your personal kopia configuration is never touched.

:::caution[The repository is not created automatically]
The first sync to a new kopia destination must be run interactively once with
`--init`, which permits `kopia repository create` when connecting finds no
repository. See [Syncing & first use](/squirrel/guides/syncing/).
:::

## How it differs from local and sftp destinations

- **Kopia verifies its own content hashes.** Whether a run counts as verified
  comes from kopia itself — a clean snapshot plus a passing `snapshot verify`.
- **`--dry-run` is refused** — kopia has no equivalent.
- **The `encrypted` key is refused** — kopia
  [encrypts](/squirrel/layouts/encrypted/) its repository itself. Keep the
  repository password safe; the repository is unreadable without it.
- **Restore goes through the kopia CLI** (`kopia snapshot restore`), since the
  repository is kopia's own format. [`squirrel restore`](/squirrel/guides/restore/)
  refuses kopia destinations and says so.

## What it proves

A verified sync says that kopia wrote a snapshot of the volume and read back
some of its files:
[`verify_files_percent`](/squirrel/reference/configuration/#kopia), 10 by
default, picked at random.

**Squirrel never frees your disk on the strength of a kopia repository**, and
refuses a kopia destination in
[`offload_requires`](/squirrel/guides/offloading/). kopia deletes old snapshots
by its own rules, so a file that is gone from the disk disappears from the
repository too. That includes a file you offload on the strength of your other
destinations: over time, the repository loses it. For a file that is no longer
on your disk, rely on the destinations in `offload_requires`.

## Bringing files back

Squirrel keeps a kopia config file per destination next to its own config. With
the repository password in the environment, `kopia` reads the repository through
it:

```sh
export KOPIA_PASSWORD='…'        # the destination's password
kopia --config-file ~/.squirrel/kopia-mirror.config snapshot list --all
kopia --config-file ~/.squirrel/kopia-mirror.config ls <snapshot id>
kopia --config-file ~/.squirrel/kopia-mirror.config snapshot restore <snapshot id>/<file> <where to put it>
```

The snapshot id is the value starting with `k` in the list. A file you
offloaded, removed here to free up space, is only in snapshots taken before you did, so pick one of those, and
do it soon: kopia removes old snapshots by its own rules. Then run
`squirrel index <volume>`.

On a machine without that config file, connect first:

```sh
kopia --config-file <new file> repository connect filesystem --path <root> --no-persist-credentials
```

## When to use kopia

Use a kopia destination when you want a backup in a **different tool's format**
for independence — so a bug or format problem in one tool cannot lose both
copies. For kopia specifically, this is preferable to driving kopia through a
[hook](/squirrel/guides/hooks/): a kopia destination lets squirrel own the
snapshot end-to-end and record the verification result, whereas a hook's exit
code never counts as a verification.
