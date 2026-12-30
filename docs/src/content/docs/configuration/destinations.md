---
title: Destinations & secrets
description: Declare local, sftp and kopia destinations, check sftp host keys, and resolve secrets from environment variables.
---

A **destination** is a named place that volumes sync to: a directory, an SFTP
server or a kopia repository. Every destination is declared in config and
referenced by name from a volume's `sync_to` list.

```toml
[destinations.usbdisk]
type = "local"
root = "/mnt/usb/squirrel"

[destinations.nas]
type      = "sftp"
host      = "nas.local"
user      = "backup"
password  = { env = "NAS_PASSWORD" }
root      = "/srv/squirrel"
encrypted = false

[destinations.offsite]
type      = "sftp"
host      = "offsite.example"
user      = "backup"
key_file  = "~/.ssh/offsite"
root      = "/data/squirrel"
encrypted = false
layout    = "packed"
```

Each destination needs a folder of its own, outside your volumes' folders, or the
next `index` takes the copies for files of that volume. Two of one `type` with the same
`root`, on `sftp` also with the same `host`, `port` and `user`, are refused when
the config is loaded, whatever their layout or encryption: they share one folder,
which would count as two places. A folder inside another one is fine, and so is
the same path on another host or for another user. Squirrel compares the config
as written, so keep two destinations from reaching one disk by different paths,
such as through a symlink, or by another spelling of the same name on a disk that
ignores upper and lower case, as on a Mac.

When two of yours are refused, remove the one you added last: the older one has
the records of files offloaded before, removed here to free up space. For a
second copy, declare a destination under
a **new name** with a folder of its own, put that name in `sync_to` and
`offload_requires`, and sync to it with `--init`. The index records what it stored
by destination name: an old name pointed at a new folder keeps its records, and
`offload` would count files that the folder doesn't hold.

## Supported types

| Type | What it is | Notes |
|---|---|---|
| `local` | A directory: a second disk, a mounted share | Requires a `.squirrel-volume` marker (see [first use](/squirrel/guides/syncing/#first-use-and-the-squirrel-volume-marker)). |
| `sftp` | A directory on an SFTP server | The server's host key must be pinned. Needs `encrypted`. |
| `kopia` | A local [kopia repository](/squirrel/layouts/kopia/) | Written by the `kopia` binary, encrypted by kopia. |

squirrel writes `local` and `sftp` destinations itself. Cloud object storage
(`s3`, `b2`, `gcs`) is not supported yet: those types are refused until squirrel
has its own cloud transport.

## Encryption

With `encrypted = true`, squirrel encrypts every file it writes to a `local` or
`sftp` destination, with a key that stays on this machine. It needs the
[packed](/squirrel/layouts/packed/) layout:

```toml
[destinations.cloudbox]
type      = "sftp"
host      = "cloudbox.example"
user      = "backup"
root      = "/srv/squirrel"
layout    = "packed"
encrypted = true
```

Every `sftp` destination has to set the key, so that a server holding your files
in clear is always your choice. See [Encryption](/squirrel/layouts/encrypted/).

## Secrets from the environment

Secrets accept either a literal string or an inline `{ env = "VAR_NAME" }` table
that is resolved at load time:

```toml
password = { env = "NAS_PASSWORD" }
```

An unset environment variable is a hard error at config load — squirrel will not
start a transfer to a misconfigured destination.

## SFTP

### Logging in

squirrel logs in with `key_file`, `password`, or both. With neither set, it uses
the keys your `ssh-agent` holds. A key file protected by a passphrase has to go
through `ssh-agent`.

### Host keys

squirrel checks the server's host key against `known_hosts_file`, or
`~/.ssh/known_hosts` when that is unset, and refuses a server the file does not
hold. The refusal prints the line that trusts it: compare the fingerprint it
shows with the server's before you add it.

```toml
[destinations.nas]
# ...
known_hosts_file    = "~/.ssh/known_hosts"
host_key_algorithms = "ssh-ed25519 ssh-rsa"     # optional: pin accepted host-key algorithms
```

### What the server should offer

Any SFTP server takes your files. One that also lets squirrel run a hash command
(`sha256sum` by default) can prove what it holds, which
[offload](/squirrel/guides/offloading/) needs before it frees space.

- A [packed](/squirrel/layouts/packed/) destination needs the command before the
  first push: files are fingerprinted only as they land. See
  [servers without a hash command](/squirrel/guides/verification/#servers-without-a-hash-command).
- A [mirror](/squirrel/layouts/mirror/) uses `sha256sum`, and `xargs` to check
  many files at once. Without them `squirrel verify`
  [downloads the copies and reads them back](/squirrel/guides/verification/#a-mirror-on-sftp).

## Choosing a layout

By default a destination **mirrors** the volume's tree. A `local` or `sftp`
destination can use the packed layout instead. See:

- [Mirror (default)](/squirrel/layouts/mirror/)
- [Packed](/squirrel/layouts/packed/)
- [Kopia](/squirrel/layouts/kopia/)

## Upgrading an older config

Squirrel refuses to load a config with settings from an older version, and says
which. [Upgrading from an older version](/squirrel/guides/upgrading/) lists what
to change them to, and what to do before that.

## Next steps

- [Configuration reference](/squirrel/reference/configuration/) — all destination
  keys in one table.
- [Syncing & first use](/squirrel/guides/syncing/) — the `--init` bootstrap.
