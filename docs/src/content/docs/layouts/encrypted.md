---
title: Encryption
description: Squirrel can't encrypt a local or sftp destination yet. Kopia destinations are encrypted today.
---

Squirrel can't encrypt a destination of its own yet. What it writes to a `local`
disk or an `sftp` server is stored in clear: file contents, file names and the
[index snapshots](/squirrel/configuration/index-snapshots/), which list the paths
of every volume. SSH protects the bytes on the way to an sftp server, not on its
disk.

That is why every `sftp` destination has to say so:

```toml
[destinations.nas]
type      = "sftp"
host      = "nas.local"
user      = "backup"
root      = "/srv/squirrel"
encrypted = false
```

`encrypted` is required on `sftp`, whatever the layout. On `local` it is optional
and defaults to `false`. `encrypted = true` is refused until squirrel can do it.
On `kopia` the key is refused, because kopia encrypts its repository itself.

## Encrypted today: kopia

A [kopia destination](/squirrel/layouts/kopia/) is an encrypted repository on a
local path, protected by the password you give it. Keep that password safe:
without it the repository can't be read.

## What is planned

- Encryption of the [packed](/squirrel/layouts/packed/) layout, on `local` and
  `sftp`. Not of mirrors.
- One key, in a key file on the machine that pushes. The destination holds no
  key.
- The open [age](https://c2sp.org/age) file format, with post-quantum keys.
