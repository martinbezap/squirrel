---
title: Installation
description: Install squirrel with go install or a prebuilt binary. Local and sftp destinations need nothing else.
---

## Install squirrel

```sh
go install github.com/mbertschler/squirrel/cmd/squirrel@latest
```

Without a Go toolchain, download a binary from the
[releases page](https://github.com/martinbezap/squirrel/releases) and put it on
your `PATH`.

Nothing else is needed: squirrel writes `local` and `sftp` destinations,
mirrored or [encrypted](/squirrel/layouts/encrypted/), and talks to
[peer nodes](/squirrel/guides/peer-sync/) itself.

## Optional: kopia

A [kopia destination](/squirrel/layouts/kopia/) needs the
[kopia](https://kopia.io) binary on your `PATH`. Install it only if you use one.

## Next steps

- [Quickstart](/squirrel/start/quickstart/) — index a volume and sync it.
- [Config file & volumes](/squirrel/configuration/config-file/) — declare what
  squirrel manages.
- [Set up a hub and a laptop](/squirrel/start/hub-and-laptop/) — two machines.
