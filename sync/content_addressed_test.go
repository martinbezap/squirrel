package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// fakeRcloneScript is the PATH-shim stand-in for the rclone binary,
// mirroring the kopia shim: it logs every argv line to
// $RCLONE_FAKE_LOG, then plays back the two subcommands the
// content-addressed push and the verify pass drive. Remote URIs
// (`remote:path`) map onto the local directory $RCLONE_FAKE_ROOT
// (after stripping the $RCLONE_FAKE_STRIP prefix, so overlay and
// underlying URIs land in the same tree); $RCLONE_FAKE_FAIL_GLOB
// injects per-destination copyto failures. lsjson hashes are derived
// from the file bytes via cksum, emitted under each requested
// --hash-type (or md5+sha1 when none is requested), with
// $RCLONE_FAKE_HASH_PREFIX simulating remote-side tampering,
// $RCLONE_FAKE_HASH_VALUE forcing an exact value, and
// $RCLONE_FAKE_NO_HASHES a backend that exposes no checksums;
// $RCLONE_FAKE_EMPTY_LISTING a directory lsjson that returns no entries;
// $RCLONE_FAKE_CAT_FAIL / $RCLONE_FAKE_STAT_FAIL inject a transient error
// into cat / lsjson --stat; and $RCLONE_FAKE_BUCKET_ABSENCE models the
// bucket backends' zero-exit empty/null reply for a missing object
// (versus sftp's canonical not-found exit).
const fakeRcloneScript = `#!/bin/sh
{
  printf 'argv:'
  for a in "$@"; do printf ' %s' "$a"; done
  printf '\n'
} >> "$RCLONE_FAKE_LOG"
if [ "$1" = "--config" ]; then shift 2; fi
cmd=$1; shift
resolve() {
  case "$1" in
  *:*)
    r="${1%%:*}"
    p="${1#*:}"
    case "$p" in
    "${RCLONE_FAKE_STRIP:-//none//}"/*) p="${p#"${RCLONE_FAKE_STRIP}"/}" ;;
    esac
    sfx=""
    case "$r" in
    *-crypt) sfx="$RCLONE_FAKE_CRYPT_SUFFIX" ;;
    esac
    printf '%s/%s%s' "$RCLONE_FAKE_ROOT" "$p" "$sfx" ;;
  *) printf '%s' "$1" ;;
  esac
}
hashtypes="" includes="" stat=0 a1="" a2=""
while [ $# -gt 0 ]; do
  case "$1" in
  --stat) stat=1 ;;
  --hash-type) shift; hashtypes="$hashtypes $1" ;;
  --include) shift; includes="$includes $1" ;;
  --checkers) shift ;;
  -R) ;;
  --*) ;;
  *) if [ -z "$a1" ]; then a1="$1"; else a2="$1"; fi ;;
  esac
  shift
done
hashes_json() {
  [ -n "$RCLONE_FAKE_NO_HASHES" ] && return
  v="$RCLONE_FAKE_HASH_VALUE"
  [ -z "$v" ] && v="${RCLONE_FAKE_HASH_PREFIX}$(cksum < "$1" | cut -d' ' -f1)"
  printf ',"Hashes":{'
  sep=""
  for t in ${hashtypes:-md5 sha1}; do
    printf '%s"%s":"%s"' "$sep" "$t" "$v"
    sep=","
  done
  printf '}'
}
entry_json() {
  size=$(wc -c < "$1" | tr -d '[:space:]')
  printf '{"Path":"%s","Name":"%s","Size":%s,"IsDir":false' "$(basename "$1")" "$(basename "$1")" "$size"
  hashes_json "$1"
  printf '}'
}
case "$cmd" in
copyto)
  case "$a2" in
  ${RCLONE_FAKE_FAIL_GLOB:-//none//}) echo "fake copyto failure for $a2" >&2; exit 1 ;;
  esac
  dst=$(resolve "$a2")
  mkdir -p "$(dirname "$dst")" && cp "$(resolve "$a1")" "$dst"
  ;;
cat)
  if [ -n "$RCLONE_FAKE_CAT_FAIL" ]; then echo "$RCLONE_FAKE_CAT_FAIL" >&2; exit 1; fi
  f=$(resolve "$a1")
  if [ ! -f "$f" ]; then
    # Bucket backends (s3/b2/gcs) cat a missing key as empty stdout on a
    # zero exit; sftp errors with a canonical "not found".
    if [ -n "$RCLONE_FAKE_BUCKET_ABSENCE" ]; then exit 0; fi
    echo "object not found: $a1" >&2; exit 3
  fi
  cat "$f"
  ;;
lsjson)
  if [ "$stat" = 1 ]; then
    if [ -n "$RCLONE_FAKE_STAT_FAIL" ]; then echo "$RCLONE_FAKE_STAT_FAIL" >&2; exit 1; fi
    f=$(resolve "$a1")
    if [ ! -f "$f" ]; then
      # Bucket backends report a missing key as a "null" stat on a zero
      # exit; sftp errors with a canonical "not found".
      if [ -n "$RCLONE_FAKE_BUCKET_ABSENCE" ]; then printf 'null\n'; exit 0; fi
      echo "object not found: $a1" >&2; exit 3
    fi
    entry_json "$f"; printf '\n'
  else
    dir=$(resolve "$a1")
    if [ ! -d "$dir" ]; then echo "directory not found: $a1" >&2; exit 3; fi
    if [ -n "$RCLONE_FAKE_EMPTY_LISTING" ]; then printf '[]\n'; exit 0; fi
    printf '['
    sep=""
    for f in "$dir"/*; do
      [ -f "$f" ] || continue
      name=$(basename "$f")
      if [ -n "$includes" ]; then
        m=0
        for inc in $includes; do [ "$name" = "$inc" ] && m=1; done
        [ "$m" = 1 ] || continue
      fi
      printf '%s' "$sep"; entry_json "$f"; sep=","
    done
    printf ']\n'
  fi
  ;;
lsf)
  # Directory listing for the layout guard's emptiness probe. An injected
  # error simulates a not-found (fresh root) or a real failure (auth etc.)
  # so the guard's fail-closed classification can be tested.
  if [ -n "$RCLONE_FAKE_LSF_ERROR" ]; then echo "$RCLONE_FAKE_LSF_ERROR" >&2; exit 1; fi
  # Resolve the base directory, then list it recursively.
  lsfsfx=""
  case "$a1" in
  *:*)
    case "${a1%%:*}" in
    *-crypt) lsfsfx="$RCLONE_FAKE_CRYPT_SUFFIX" ;;
    esac
    p="${a1#*:}"
    case "$p" in
    # The destination root itself, with nothing below it: what the layout
    # guard's emptiness probe asks for on a plain (non-overlay) remote,
    # where the URI carries the root and no subpath.
    "${RCLONE_FAKE_STRIP:-//none//}") p="" ;;
    "${RCLONE_FAKE_STRIP:-//none//}"/*) p="${p#"${RCLONE_FAKE_STRIP}"/}" ;;
    esac
    dir="$RCLONE_FAKE_ROOT/$p" ;;
  *) dir="$a1" ;;
  esac
  # Real rclone lsf prints each name *relative* to the directory it was
  # given, so callers that match on a file's own name work (the emptiness
  # probe skipping volume markers, the snapshot listings matching the
  # index- prefix). Listed through a crypt overlay it reports decrypted
  # names too — without the data suffix it appends on the underlying
  # remote — so the suffix comes off here as well.
  # A file without the suffix was not written through the overlay, and
  # real rclone skips it there as an undecryptable name.
  [ -d "$dir" ] && find "$dir" -type f | while IFS= read -r n; do
    n="${n#"$dir"/}"
    if [ -n "$lsfsfx" ]; then
      case "$n" in
      *"$lsfsfx") n="${n%"$lsfsfx"}" ;;
      *) continue ;;
      esac
    fi
    printf '%s\n' "$n"
  done
  exit 0
  ;;
*) echo "unexpected rclone subcommand: $cmd $*" >&2; exit 64 ;;
esac
`

// caFixture is the content-addressed analogue of syncFixture: a store,
// a fake-rclone wrapper, and one volume syncing to one crypt sftp
// destination with layout = "content-addressed". fakeRoot is the local
// directory the shim materialises the remote into.
type caFixture struct {
	store    *store.Store
	rcl      *Rclone
	cfg      *config.Config
	pair     Pair
	fakeRoot string
	logPath  string
}

func setupContentAddressedFixture(t *testing.T) *caFixture {
	t.Helper()
	f := setupCAFixture(t, `[destinations.offsite]
type   = "sftp"
host   = "remote.invalid"
user   = "u"
root   = "/data"
layout = "content-addressed"

[destinations.offsite.crypt]
password = "obscured-pw"
`, "/data")
	// Crypt reality: files written through the overlay carry rclone
	// crypt's data suffix on the underlying remote, which is where
	// scan-back and verify list from. The shim appends the suffix on
	// overlay writes so those listings see what real rclone would.
	t.Setenv("RCLONE_FAKE_CRYPT_SUFFIX", cryptDataSuffix)
	// The crypt suffix is now in force, so the marker must be re-seeded
	// at the suffixed path the overlay resolves to.
	f.seedMarker(t, "pics", "docs")
	f.seedNamingMarker(t)
	return f
}

// setupCAFixture is the destination-configurable body of
// setupContentAddressedFixture. destBlock declares the `offsite`
// destination; strip is the destination root the shim removes from
// underlying-remote URIs so they land in the same fake tree as the
// crypt overlay's root-relative paths.
func setupCAFixture(t *testing.T, destBlock, strip string) *caFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake rclone shim is a POSIX shell script")
	}
	dir := t.TempDir()
	binPath := filepath.Join(dir, "rclone")
	if err := os.WriteFile(binPath, []byte(fakeRcloneScript), 0o755); err != nil {
		t.Fatalf("write fake rclone: %v", err)
	}
	fakeRoot := filepath.Join(dir, "remote")
	logPath := filepath.Join(dir, "calls.log")
	t.Setenv("RCLONE_FAKE_LOG", logPath)
	t.Setenv("RCLONE_FAKE_ROOT", fakeRoot)
	t.Setenv("RCLONE_FAKE_FAIL_GLOB", "")
	t.Setenv("RCLONE_FAKE_STRIP", strip)
	t.Setenv("RCLONE_FAKE_NO_HASHES", "")
	t.Setenv("RCLONE_FAKE_HASH_VALUE", "")
	t.Setenv("RCLONE_FAKE_HASH_PREFIX", "")
	t.Setenv("RCLONE_FAKE_CRYPT_SUFFIX", "")
	t.Setenv("RCLONE_FAKE_LSF_ERROR", "")
	t.Setenv("RCLONE_FAKE_CAT_FAIL", "")
	t.Setenv("RCLONE_FAKE_STAT_FAIL", "")
	t.Setenv("RCLONE_FAKE_BUCKET_ABSENCE", "")

	root := t.TempDir()
	volPath := filepath.Join(root, "src")
	docsPath := filepath.Join(root, "docs-src")
	for _, p := range []string{volPath, docsPath} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	s, err := store.Open(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	cfgPath := filepath.Join(root, "config.toml")
	cfgBody := destBlock + `
[volumes.pics]
path    = "` + volPath + `"
sync_to = ["offsite"]

[volumes.docs]
path    = "` + docsPath + `"
sync_to = ["offsite"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	pairs, err := PairsFor(cfg, "pics", "")
	if err != nil {
		t.Fatalf("PairsFor: %v", err)
	}
	rcl := &Rclone{Binary: binPath, Config: filepath.Join(root, "rclone.conf")}
	if err := os.WriteFile(rcl.Config, []byte{}, 0o600); err != nil {
		t.Fatalf("seed rclone.conf: %v", err)
	}
	f := &caFixture{store: s, rcl: rcl, cfg: cfg, pair: pairs[0], fakeRoot: fakeRoot, logPath: logPath}
	// Pre-bootstrap the per-volume markers so the remote-marker gate
	// (#150) lets these pushes through, mirroring how syncFixture seeds
	// the local mirror marker. The crypt-suffix env is still empty here,
	// so a crypt fixture re-seeds after setting it (see
	// setupContentAddressedFixture / setupPackedFixture); the plain
	// re-seed is idempotent, and any extra file at the volume root is
	// never enumerated by the object/segment listings.
	f.seedMarker(t, "pics", "docs")
	return f
}

// seedMarker bootstraps the per-volume .squirrel-volume marker on the
// fixture's fake remote via the real rclone-mediated write path, so it
// lands at exactly the URI the push later reads (honouring the crypt
// suffix in force when called).
func (f *caFixture) seedMarker(t *testing.T, volumes ...string) {
	t.Helper()
	for _, v := range volumes {
		if err := ensureRemoteDestinationMarker(context.Background(), f.store, f.rcl, f.cfg.Destinations["offsite"], v, true); err != nil {
			t.Fatalf("seed remote marker for %q: %v", v, err)
		}
	}
}

// seedNamingMarker stamps the naming marker on the fixture's fake remote
// through the real write path, so the root looks like one an earlier keyed
// push established.
func (f *caFixture) seedNamingMarker(t *testing.T) {
	t.Helper()
	h := &rcloneArtifacts{store: f.store, rcl: f.rcl, dest: f.cfg.Destinations["offsite"]}
	if err := h.writeNamingMarker(context.Background()); err != nil {
		t.Fatalf("seed %s: %v", namingMarkerName, err)
	}
}

// wipeRemote empties the fake remote, leaving the destination root as
// squirrel would find a brand-new one.
func (f *caFixture) wipeRemote(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(f.fakeRoot); err != nil {
		t.Fatalf("wipe remote: %v", err)
	}
}

// seedUnmarkedRoot leaves the remote holding objects under their own
// BLAKE3 names and no naming marker.
func (f *caFixture) seedUnmarkedRoot(t *testing.T, contents ...string) {
	t.Helper()
	f.wipeRemote(t)
	for _, c := range contents {
		seedRemoteFile(t, f, ObjectsDirName, blake3Hex(c))
	}
}

// remoteEntries lists every file and directory under the fake remote,
// relative to its root; a remote never written to lists as empty.
func (f *caFixture) remoteEntries(t *testing.T) []string {
	t.Helper()
	var rels []string
	err := filepath.WalkDir(f.fakeRoot, func(p string, _ fs.DirEntry, err error) error {
		if err != nil || p == f.fakeRoot {
			return err
		}
		rel, err := filepath.Rel(f.fakeRoot, p)
		rels = append(rels, rel)
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("walk remote: %v", err)
	}
	return rels
}

func (f *caFixture) write(t *testing.T, name, content string) {
	t.Helper()
	p := filepath.Join(f.pair.Volume.Path, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *caFixture) mtimeNs(t *testing.T, name string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(f.pair.Volume.Path, name))
	if err != nil {
		t.Fatalf("stat %s: %v", name, err)
	}
	return fi.ModTime().UnixNano()
}

func (f *caFixture) index(t *testing.T) {
	t.Helper()
	if _, err := index.Index(context.Background(), f.store, f.pair.Volume.Path, index.Options{Name: "pics"}); err != nil {
		t.Fatalf("index.Index: %v", err)
	}
}

func (f *caFixture) sync(t *testing.T) (Report, error) {
	t.Helper()
	return RunPair(context.Background(), f.store, Tools{Rclone: f.rcl}, f.pair, Options{})
}

func (f *caFixture) volumeID(t *testing.T) int64 {
	t.Helper()
	v, err := f.store.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	return v.ID
}

// remotePath maps a destination subpath to where the shim materialised
// it: objects/ lives at the root, manifest segments per volume.
func (f *caFixture) remotePath(parts ...string) string {
	return filepath.Join(append([]string{f.fakeRoot}, parts...)...)
}

// remoteBlob is remotePath for file artifacts written through the crypt
// overlay: when the fixture simulates crypt's data suffix, on-disk file
// names carry it. Directory paths keep using remotePath.
func (f *caFixture) remoteBlob(parts ...string) string {
	return f.remotePath(parts...) + os.Getenv("RCLONE_FAKE_CRYPT_SUFFIX")
}

// dest is the destination every fixture push targets.
func (f *caFixture) dest() *config.Destination { return f.cfg.Destinations["offsite"] }

// objectBlob is where the object for the content hashing to hashHex
// landed, under the basename the destination stores it by.
func (f *caFixture) objectBlob(t *testing.T, hashHex string) string {
	t.Helper()
	return f.remoteBlob(ObjectsDirName, namerFor(f.dest()).object(mustHex(t, hashHex)))
}

// packBlob is objectBlob for a pack, named by the pack key a placement map
// records.
func (f *caFixture) packBlob(t *testing.T, packHex string) string {
	t.Helper()
	return f.remoteBlob(PacksDirName, namerFor(f.dest()).pack(mustHex(t, packHex)))
}

// volumeBlob joins parts under the destination's directory for volume,
// which is keyed on an encrypted destination.
func (f *caFixture) volumeBlob(t *testing.T, volume string, parts ...string) string {
	t.Helper()
	return f.remoteBlob(append([]string{namerFor(f.dest()).volumeDir(volume)}, parts...)...)
}

func (f *caFixture) readSegment(t *testing.T, runID int64) []ManifestEntry {
	t.Helper()
	data, err := os.ReadFile(f.volumeBlob(t, "pics", ManifestDirName, fmt.Sprintf("run-%d", runID)))
	if err != nil {
		t.Fatalf("read manifest segment: %v", err)
	}
	var entries []ManifestEntry
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var e ManifestEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("parse manifest line %q: %v", line, err)
		}
		entries = append(entries, e)
	}
	return entries
}

// TestRemoteRootEmptyClassifiesErrors guards the layout guard's fail-closed
// contract: only rclone's canonical not-found reads as an empty (fresh)
// root; any other lsf error must surface so the guard refuses rather than
// mistaking a broken probe (auth, network) for a wiped destination.
func TestRemoteRootEmptyClassifiesErrors(t *testing.T) {
	f := setupContentAddressedFixture(t)
	ctx := context.Background()

	// A canonical directory-not-found is a fresh root.
	t.Setenv("RCLONE_FAKE_LSF_ERROR", "2020/01/01 ERROR : directory not found")
	empty, err := f.rcl.remoteRootEmpty(ctx, "offsite:/data", []string{volmark.MarkerName})
	if err != nil || !empty {
		t.Fatalf("not-found lsf = (%t, %v), want (true, nil)", empty, err)
	}

	// An auth/network error must surface so the guard fails closed — never
	// reported as an empty root just because stdout was empty.
	t.Setenv("RCLONE_FAKE_LSF_ERROR", "Failed to create file system: 401 Unauthorized")
	empty, err = f.rcl.remoteRootEmpty(ctx, "offsite:/data", []string{volmark.MarkerName})
	if err == nil {
		t.Fatalf("auth lsf error swallowed (empty=%t); guard would proceed instead of refusing", empty)
	}
	if empty {
		t.Fatalf("auth lsf error reported empty root; must be false")
	}
}

// seedRemoteFile writes one file under the fixture's remote root, standing
// in for the bytes a prior (mirror) era left there so the root is non-empty.
func seedRemoteFile(t *testing.T, f *caFixture, parts ...string) {
	t.Helper()
	p := f.remoteBlob(parts...)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir remote file dir: %v", err)
	}
	if err := os.WriteFile(p, []byte("mirror-era-bytes"), 0o644); err != nil {
		t.Fatalf("seed remote file: %v", err)
	}
}
