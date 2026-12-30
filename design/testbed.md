# Testbed: the reference setup on one machine

How the [reference setup](reference-setup.md) is simulated on a single
development machine with real commands, real binaries, and no
containers. A squirrel "machine" is nothing but a config file, an
index database, a node name, and (usually) an agent listener — so five
machines are five processes on loopback ports.

## Mapping

| Reference | Testbed stand-in | Why it's faithful |
|---|---|---|
| nas, laptop, homepc, htpc | 4 × `squirrel agent`, each with its own config + db + `node_name`, on `127.0.0.1:750{1..4}` | Node identity lives in (config, db, name) — the code never cares that the "machines" share a kernel |
| LAN between household machines | the peer-sync API itself — bytes stream to `[nodes.X] endpoint` alongside the plan | Since v4 a peer is one address; there is no separate byte-path to stand in for, and the loopback agents exercise the real transport |
| cloudbox (an SFTP storage box that also runs `sha256sum`) | OpenSSH `sshd`, run by the current user on `127.0.0.1:2222`, serving a folder ([recipe](#cloudbox-an-sshd-of-your-own)) | A real SFTP server with a real host key, so the `known_hosts_file` UX is exercised too |
| s3archive | none until squirrel has its own cloud transport | — |
| the household's password manager | a copy of `nas/key.txt` kept outside `nas/`, deleted with the testbed | The key and its kit are throwaway |
| kopia-mirror | `kopia` binary + a repo directory | Same as production: squirrel drives the CLI |
| usb disk | a plain directory; "unplugging" = renaming it. On macOS, an exFAT disk image (`hdiutil create -fs ExFAT -type SPARSE`, attached with `-mountpoint`) is closer: it folds case and gets macOS's `._` companion files; "unplugging" = `hdiutil detach` | `local` destination + marker semantics don't care about hardware |

Deliberately not simulated: Synology/QNAP packaging (below squirrel) and real
network partitions — a dead machine or dark destination is simulated by stopping
its process, which is also what the failure looks like to the surviving side.

## cloudbox: an `sshd` of your own

Tried on macOS with the system's OpenSSH. Run it in a POSIX shell from the repo
root. The server runs as you, listens on loopback only and accepts one throwaway
key. A second instance on port 2223 runs no programs (`ForceCommand
internal-sftp`): it shows what a server without a hash command looks like.

Both roots lie under the repo, so the repo's path may hold only letters, digits,
`.`, `_`, `-` and `/`. With any other character squirrel runs no hash command on
either server.

```sh
C=$PWD/.testbed/cloudbox
mkdir -p $C/data $C/nohash
ssh-keygen -q -t ed25519 -N '' -f $C/host_key
ssh-keygen -q -t ed25519 -N '' -f $C/client_key
cp $C/client_key.pub $C/authorized_keys

cat > $C/sshd_config <<EOF
ListenAddress 127.0.0.1:2222
HostKey $C/host_key
AuthorizedKeysFile $C/authorized_keys
PidFile $C/sshd.pid
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM no
StrictModes no
Subsystem sftp internal-sftp
EOF
sed -e 's/:2222$/:2223/' -e 's/sshd\.pid$/sshd-nohash.pid/' $C/sshd_config > $C/sshd_config.nohash
echo 'ForceCommand internal-sftp' >> $C/sshd_config.nohash

/usr/sbin/sshd -f $C/sshd_config -E $C/sshd.log
/usr/sbin/sshd -f $C/sshd_config.nohash -E $C/sshd-nohash.log

# pin the host key for both ports
for port in 2222 2223; do
  printf '[127.0.0.1]:%s %s\n' $port "$(cut -d' ' -f1,2 $C/host_key.pub)"
done > $C/known_hosts
```

An encrypted, packed push with fake files to both, then verify, an offload
preview and a restore. `squirrel key new` runs only in a terminal: it shows the
recovery kit and waits for you to paste it back, here from your own screen.

```sh
N=$PWD/.testbed/nas
mkdir -p $N/volumes/photos/2024
head -c 3000000 /dev/urandom > $N/volumes/photos/2024/raw.raw
for i in 1 2 3 4 5; do head -c 20000 /dev/urandom > $N/volumes/photos/2024/img-$i.jpg; done

cat > $N/config.toml <<EOF
db        = "$N/index.db"
node_name = "nas"

[volumes.photos]
path             = "$N/volumes/photos"
sync_to          = ["cloudbox", "cloudbox-nohash"]
offload_requires = ["cloudbox", "cloudbox-nohash"]

[destinations.cloudbox]
type             = "sftp"
host             = "127.0.0.1"
port             = "2222"
user             = "$(id -un)"
key_file         = "$C/client_key"
known_hosts_file = "$C/known_hosts"
root             = "$C/data"
encrypted        = true
layout           = "packed"
pack_threshold   = "1MiB"

[destinations.cloudbox-nohash]
type             = "sftp"
host             = "127.0.0.1"
port             = "2223"
user             = "$(id -un)"
key_file         = "$C/client_key"
known_hosts_file = "$C/known_hosts"
root             = "$C/nohash"
encrypted        = true
layout           = "packed"
pack_threshold   = "1MiB"
EOF

sq() { go run ./cmd/squirrel --config $N/config.toml "$@"; }
sq key new
cp $N/key.txt $PWD/.testbed/recovery-kit.txt   # the password manager's copy
sq key check < $PWD/.testbed/recovery-kit.txt
sq index photos
sq sync photos --init
sq verify
sq offload photos . --dry-run
for dest in cloudbox cloudbox-nohash; do
  sq restore photos --from $dest --to $PWD/.testbed/restore-$dest
  diff -r -x .squirrel-volume $N/volumes/photos $PWD/.testbed/restore-$dest
done

# nothing on either server is readable: every file starts with the age header
find $C/data $C/nohash -type f -exec sh -c 'head -c 21 "$1"; echo' _ {} \; | sort | uniq -c
```

On `cloudbox-nohash` the push succeeds with warnings that its files have no
fingerprint, `verify` counts them as `pending`, and the offload preview shows
`cloudbox` satisfied for all six files and `cloudbox-nohash` for none. Both
restores match the source.

Then lose the nas: its files, index and key file. The config and the kit are
what is left.

```sh
mv $N/volumes $N/lost && rm $N/index.db* $N/key.txt
cp $PWD/.testbed/recovery-kit.txt $N/key.txt && chmod 600 $N/key.txt
sq restore --whole-computer --from cloudbox --execute --yes
diff -r -x .squirrel-volume $N/lost/photos $N/volumes/photos
```

Stop the servers when done:

```sh
kill $(cat $C/sshd.pid) $(cat $C/sshd-nohash.pid)
```

## Binaries via mise

kopia installs like the repo's own tools in `mise.toml`, from the mise registry:

```toml
[tools]
kopia = "latest"
```

## Layout on disk

Everything under a git-ignored `.testbed/` at the repo root:

```
.testbed/
  nas/      config.toml  key.txt  index.db  volumes/{photos,docs,media}/
  laptop/   config.toml  index.db  volumes/{photos,docs}/
  homepc/   config.toml  index.db  volumes/{photos,docs}/  usb/
  htpc/     config.toml  index.db  volumes/{media,photos}/
  cloudbox/ data/  nohash/         # sftp roots, beside the servers' keys and configs
  kopia/    repo/
  certs/    …                      # self-signed per agent + pinned fingerprints
```

Plus a small, seeded data generator: photo trees by year (a few large
"RAW" files above `pack_threshold`, many small JPEGs below it — so the
packed layout exercises both streams), docs, and a couple of
multi-GiB-shaped media files (sparse or truncated sizes where the test
only needs metadata realism).

## Time compression

Reference cadences are hours; the testbed cannot wait. Same config
keys, smaller values: `sync_every = "30s"`, `scan_interval = "2m"`,
`offload_max_evidence_age = "5m"`. Everything accepts a
`time.Duration`, so nothing needs code changes — and if a cadence
turns out to have an undocumented floor, that's a finding.

## The walk

The testbed exists to run the
[lifecycle checkpoints](reference-setup.md#lifecycle-checkpoints) in
order, as the user would: bootstrap each machine by hand *once*
(scripting the bootstrap away before feeling it would defeat the
purpose — the friction there is data), then let the agents run,
watching through `squirrel tui` on each node. Every rough edge goes
into a friction log with severity; failure injection (kill cloudbox's
`sshd` for a "month", corrupt an object in `cloudbox/data`, rename the usb
dir, delete `nas/` but for its config and secrets and restore it from cloudbox
with the kit, edit the same doc on two nodes between cadences) covers
checkpoints 6–8.

Once the manual walk has produced the friction log, a `testbed up`
script can automate the environment for regression-walking fixes —
the script encodes what we learned, not the other way around.
