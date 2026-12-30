---
title: Config file & volumes
description: Squirrel is configured via a TOML file declaring the index database, volumes, and their destinations. Nothing is implicit.
---

Squirrel is configured via a TOML file at `~/.squirrel/config.toml`. Override the
location with `--config <path>` or the `SQUIRREL_CONFIG` environment variable.

Every volume and destination squirrel touches must be declared there — there is
no implicit "just point at a directory" mode. Unknown fields, missing required
fields, and unset environment variables are rejected immediately.

## A minimal config

```toml
db = "~/.squirrel/index.db"

[volumes.pictures]
path    = "~/Pictures"
sync_to = ["nas", "offsite"]

[volumes.docs]
path    = "~/Documents"
sync_to = ["nas"]

[destinations.nas]
type   = "local"
root   = "/mnt/nas/squirrel"
format = "mirror"

[destinations.offsite]
type      = "sftp"
host      = "offsite.example"
user      = "backup"
root      = "/data/squirrel"
format    = "encrypted"
```

Every `local` and `sftp` destination names its
[`format`](/squirrel/configuration/destinations/#format).

## The database

```toml
db = "~/.squirrel/index.db"
```

`db` is the path to the SQLite index database. It is created on first use and
migrated forward on every open. Resolution precedence for the database path is:

1. the `--db` flag,
2. the `db` field in config,
3. the built-in default `$HOME/.squirrel/index.db`.

The default is for the default config file and for a machine without one. A
config you name with `--config` or `SQUIRREL_CONFIG` has to exist and to carry
the `db` line: without the line and without `--db`, every command that needs the
index stops, and
[`config check`](/squirrel/reference/cli/#squirrel-config-check) fails. The
[agent](/squirrel/guides/agent/#database-path-precedence) also takes
`[agent] db`.

Storage is SQLite via the pure-Go `modernc.org/sqlite`; WAL mode is enabled at
open.

## Volumes

A **volume** is a named local directory that squirrel indexes and syncs. Each
volume declares a `path` and, optionally, the destinations it syncs to.

```toml
[volumes.pictures]
path    = "~/Pictures"
sync_to = ["nas", "offsite"]
```

| Key | Required | Meaning |
|---|---|---|
| `path` | yes | Absolute (or `~`-relative) path to the volume's root directory. |
| `sync_to` | no | List of destination names to push to. A volume with no `sync_to` can still be indexed. |
| `offload_requires` | no | Per-volume [offload](/squirrel/guides/offloading/) policy — targets whose durability must cover a file before its local bytes may be deleted. |
| `offload_max_evidence_age` | no | Optional staleness bound on offload durability evidence. |
| `offload_min_age` | no | How long a file has to be unchanged before `offload` frees it. Default `"168h"`, seven days. |

List the volumes squirrel knows about:

```sh
squirrel volumes
```

Symlinks are skipped during indexing, and so are files with one of the
[ignored names](/squirrel/reference/configuration/#ignored-names).

## Precedence & environment

- `--config <path>` or `$SQUIRREL_CONFIG` overrides the default config location.
- `--db <path>` overrides the `db` field for a single invocation.

## The key file

The [encryption](/squirrel/layouts/encrypted/) key lives in `key.txt` beside the
config file, so `--config` and `$SQUIRREL_CONFIG` move it too. It has to lie
outside every volume, which would otherwise copy it along with your files:
squirrel refuses such a config. The config file holds no key, but keep a copy of
it in your password manager beside the
[recovery kit](/squirrel/start/quickstart/#what-to-keep-in-your-password-manager).

## Next steps

- [Destinations & secrets](/squirrel/configuration/destinations/) — declare where
  volumes sync to.
- [Index snapshots](/squirrel/configuration/index-snapshots/) — automatic
  redundancy for the catalog itself.
- [Configuration reference](/squirrel/reference/configuration/) — every config
  key in one place.
