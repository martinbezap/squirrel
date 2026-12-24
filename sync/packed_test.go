package sync

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// setupPackedFixture reuses the content-addressed fake-rclone harness with
// a packed destination: a small pack_threshold routes tiny files into packs
// while a larger file still lands as an object. The shim's copyto/lsjson
// playback is layout-agnostic, so the caFixture helpers work unchanged.
func setupPackedFixture(t *testing.T, threshold string) *caFixture {
	t.Helper()
	f := setupCAFixture(t, fmt.Sprintf(`[destinations.offsite]
type   = "sftp"
host   = "remote.invalid"
user   = "u"
root   = "/data"
layout = "packed"
pack_threshold = %q
pack_size      = "512MiB"
zstd_level     = 3

[destinations.offsite.crypt]
password = "obscured-pw"
`, threshold), "/data")
	t.Setenv("RCLONE_FAKE_CRYPT_SUFFIX", cryptDataSuffix)
	// The crypt suffix is now in force, so the marker must be re-seeded
	// at the suffixed path the overlay resolves to.
	f.seedMarker(t, "pics", "docs")
	f.seedNamingMarker(t)
	return f
}

func (f *caFixture) readPlacementMap(t *testing.T, runID int64) []PlacementEntry {
	t.Helper()
	data, err := os.ReadFile(f.remoteBlob(PacksDirName, fmt.Sprintf("map-%d", runID)))
	if err != nil {
		t.Fatalf("read placement map: %v", err)
	}
	var out []PlacementEntry
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var p PlacementEntry
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			t.Fatalf("parse placement line %q: %v", line, err)
		}
		out = append(out, p)
	}
	return out
}

// packOf is the pack the placement map of run runID names.
func (f *nativeContentFixture) packOf(t *testing.T, runID int64) store.Pack {
	t.Helper()
	placements := f.readPlacementMap(t, runID)
	if len(placements) == 0 {
		t.Fatalf("placement map of run %d is empty", runID)
	}
	pack, err := f.store.GetPackByKey(context.Background(), mustHex(t, placements[0].Pack))
	if err != nil {
		t.Fatalf("GetPackByKey: %v", err)
	}
	return pack
}

func (f *nativeContentFixture) remotePackOf(t *testing.T, runID int64) store.RemotePack {
	t.Helper()
	rp, err := f.store.GetRemotePack(context.Background(), f.packOf(t, runID).ID, "vault")
	if err != nil {
		t.Fatalf("GetRemotePack: %v", err)
	}
	return rp
}

// TestPackedSizeRouting: a file at/above the threshold lands as an object,
// a file below it lands inside a pack (not as an object), and the pack, its
// local rows, and the placement map all reflect the small file.
func TestPackedSizeRouting(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "16B")
	big := strings.Repeat("B", 64)
	f.write(t, "big.bin", big)      // >= threshold -> object
	f.write(t, "small.txt", "tiny") // < threshold -> pack
	f.index(t)
	rep := f.mustPush(t)

	if _, err := os.Stat(f.objectPath(big)); err != nil {
		t.Fatalf("large file did not land as an object: %v", err)
	}
	if _, err := os.Stat(f.objectPath("tiny")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("small file wrongly landed as an object: %v", err)
	}

	placements := f.readPlacementMap(t, rep.RunID)
	if len(placements) != 1 || placements[0].Blake3 != blake3Hex("tiny") || placements[0].Length != 4 {
		t.Fatalf("placement map = %+v, want one tiny entry", placements)
	}
	pack := f.packOf(t, rep.RunID)
	m, err := f.store.GetPackMember(context.Background(), f.row(t, "small.txt").ContentID, "vault")
	if err != nil {
		t.Fatalf("GetPackMember small: %v", err)
	}
	if m.PackID != pack.ID || m.ByteLength != 4 {
		t.Fatalf("pack member = %+v, want pack %d length 4", m, pack.ID)
	}

	bigID := f.row(t, "big.bin").ContentID
	if has, _ := f.store.HasRemoteObject(context.Background(), bigID, "vault"); !has {
		t.Fatalf("large file has no remote_objects record")
	}
	if _, err := f.store.GetPackMember(context.Background(), bigID, "vault"); !store.IsNotFound(err) {
		t.Fatalf("large file wrongly recorded as a pack member")
	}
}

// mustPackKeyOf returns the single pack key the fixture produced, read out
// of the placement maps at the destination: an encrypted destination's pack
// filename is its keyed name (namer.pack), and the map records the key.
func mustPackKeyOf(t *testing.T, f *caFixture) []byte {
	t.Helper()
	entries, err := os.ReadDir(f.remotePath(PacksDirName))
	if err != nil {
		t.Fatalf("read packs dir: %v", err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), packMapPrefix) {
			continue
		}
		data, err := os.ReadFile(f.remotePath(PacksDirName, e.Name()))
		if err != nil {
			t.Fatalf("read placement map %s: %v", e.Name(), err)
		}
		for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			if line == "" {
				continue
			}
			var pe PlacementEntry
			if err := json.Unmarshal([]byte(line), &pe); err != nil {
				t.Fatalf("parse placement line %q: %v", line, err)
			}
			seen[pe.Pack] = true
		}
	}
	if len(seen) != 1 {
		t.Fatalf("want exactly one pack at the destination, placement maps name %d", len(seen))
	}
	for hexKey := range seen {
		key, err := hex.DecodeString(hexKey)
		if err != nil {
			t.Fatalf("pack key %q not hex: %v", hexKey, err)
		}
		return key
	}
	return nil
}

// remotePackOf returns the remote_packs upload record for the single pack
// the fixture produced on the offsite destination.
func (f *caFixture) remotePackOf(t *testing.T) store.RemotePack {
	t.Helper()
	pack, err := f.store.GetPackByKey(context.Background(), mustPackKeyOf(t, f))
	if err != nil {
		t.Fatalf("GetPackByKey: %v", err)
	}
	rp, err := f.store.GetRemotePack(context.Background(), pack.ID, "offsite")
	if err != nil {
		t.Fatalf("GetRemotePack: %v", err)
	}
	return rp
}

// TestPackedDurabilityNotCertified pins both sides of the three-artifact
// gate seam: with a pack fingerprint the run certifies durability; with the
// fingerprint pending (the server runs no hash command) the run still
// succeeds but the vector is NOT advanced — unverified packed content is
// never counted durable.
func TestPackedDurabilityNotCertified(t *testing.T) {
	t.Run("certified after fingerprint", func(t *testing.T) {
		f := setupNativeContentFixture(t, localContent, "1MiB")
		f.write(t, "small.txt", "tiny")
		f.index(t)
		rep := f.mustPush(t)

		if rep.Verification.Verified() {
			t.Fatalf("packed push reported verified; presence+size is not content-verified")
		}
		if rep.Fingerprints != 1 {
			t.Fatalf("Fingerprints = %d, want 1", rep.Fingerprints)
		}
		if rp := f.remotePackOf(t, rep.RunID); !rp.Checksum.Valid || !rp.VerifiedAtNs.Valid {
			t.Fatalf("remote pack = %+v, want a verified fingerprint", rp)
		}
		if vector := f.vector(t); len(vector) != 1 || vector[0].VerifyMethod != store.VerifyMethodFingerprint {
			t.Fatalf("vector = %+v, want one fingerprint-verified component", vector)
		}
	})

	t.Run("not certified while pending", func(t *testing.T) {
		f := setupNativeContentFixture(t, sftpContentNoPrograms, "1MiB")
		f.write(t, "small.txt", "tiny")
		f.index(t)
		rep := f.mustPush(t)

		if rep.Fingerprints != 0 {
			t.Fatalf("Fingerprints = %d, want 0 while pending", rep.Fingerprints)
		}
		if rp := f.remotePackOf(t, rep.RunID); rp.Checksum.Valid || rp.VerifiedAtNs.Valid {
			t.Fatalf("remote pack = %+v, want a pending pair (no fabricated fingerprint)", rp)
		}
		if !warnsContains(rep.Warnings, "no confirmed fingerprint") {
			t.Fatalf("Warnings = %v, want a not-advanced advisory", rep.Warnings)
		}
		if vector := f.vector(t); len(vector) != 0 {
			t.Fatalf("vector = %+v, want empty (pending fingerprint must not certify)", vector)
		}
	})
}

// TestPackedLaterRunHeldByPendingPack is the friction-log F13(a) fix: a
// later run whose own pack is fingerprint-verified must NOT advance the
// vector while an earlier run's pack is still pending.
func TestPackedLaterRunHeldByPendingPack(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContentNoPrograms, "1MiB")
	f.write(t, "one.txt", "first")
	f.index(t)
	f.mustPush(t)

	f.offersHashCommand(t)
	f.write(t, "two.txt", "second")
	f.index(t)
	rep := f.mustPush(t)
	if rp := f.remotePackOf(t, rep.RunID); !rp.Checksum.Valid {
		t.Fatalf("run B's pack = %+v, want it fingerprinted", rp)
	}
	if vector := f.vector(t); len(vector) != 0 {
		t.Fatalf("vector = %+v, want empty: run B must not advance past run A's pending pack", vector)
	}
}

// TestPackedAssemblyDeterministic: the same input set produces byte-for-byte
// identical pack bytes and the same pack key.
func TestPackedAssemblyDeterministic(t *testing.T) {
	srcs := writePackSources(t, map[string]string{
		"one":   "first content",
		"two":   "second content",
		"three": "third content",
	})
	key1, bytes1 := buildPackBytes(t, srcs)
	key2, bytes2 := buildPackBytes(t, srcs)
	if !bytes.Equal(key1, key2) {
		t.Fatalf("pack keys differ across builds: %x vs %x", key1, key2)
	}
	if !bytes.Equal(bytes1, bytes2) {
		t.Fatalf("pack bytes differ across builds (len %d vs %d)", len(bytes1), len(bytes2))
	}
}

// TestPackedStockTarRecoverable: a produced pack decompresses with the
// stock zstd + archive/tar readers, and every member's bytes round-trip by
// hash — recoverable without squirrel.
func TestPackedStockTarRecoverable(t *testing.T) {
	contents := map[string]string{
		"alpha": "the quick brown fox",
		"beta":  "jumps over the lazy dog",
		"gamma": strings.Repeat("z", 500),
	}
	srcs := writePackSources(t, contents)
	_, packBytes := buildPackBytes(t, srcs)

	zr, err := zstd.NewReader(bytes.NewReader(packBytes))
	if err != nil {
		t.Fatalf("zstd reader: %v", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	seen := 0
	wantByHash := map[string]string{}
	for _, c := range contents {
		wantByHash[blake3Hex(c)] = c
	}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read member %s: %v", hdr.Name, err)
		}
		if blake3Hex(string(data)) != hdr.Name {
			t.Fatalf("member %s bytes do not hash to its name", hdr.Name)
		}
		if want, ok := wantByHash[hdr.Name]; !ok || string(data) != want {
			t.Fatalf("unexpected member %s = %q", hdr.Name, data)
		}
		// Normalized header fields.
		if hdr.ModTime.Unix() != 0 || hdr.Uid != 0 || hdr.Gid != 0 {
			t.Fatalf("member %s header not normalized: %+v", hdr.Name, hdr)
		}
		seen++
	}
	if seen != len(contents) {
		t.Fatalf("recovered %d members, want %d", seen, len(contents))
	}
}

// TestPackedDRReplay: from the placement map alone, the recorded
// offset/length slice the uncompressed tar at the right member bytes —
// the disaster-recovery path a small external script would take.
func TestPackedDRReplay(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	files := map[string]string{
		"docs/a.txt": "content of a",
		"docs/b.txt": "content of b, longer",
		"c.txt":      "c",
	}
	for name, content := range files {
		f.write(t, name, content)
	}
	f.index(t)
	rep := f.mustPush(t)

	pathToHash := map[string]string{}
	for _, e := range f.readSegment(t, rep.RunID) {
		if e.Status == store.StatusPresent {
			pathToHash[e.Path] = e.Blake3
		}
	}
	placeByHash := map[string]PlacementEntry{}
	for _, p := range f.readPlacementMap(t, rep.RunID) {
		placeByHash[p.Blake3] = p
	}

	for name, content := range files {
		hash, ok := pathToHash[name]
		if !ok {
			t.Fatalf("no manifest entry for %s", name)
		}
		place, ok := placeByHash[hash]
		if !ok {
			t.Fatalf("no placement for %s (%s)", name, hash)
		}
		packBytes, err := os.ReadFile(f.atDestination(PacksDirName, place.Pack))
		if err != nil {
			t.Fatalf("read pack %s: %v", place.Pack, err)
		}
		tarBytes := decompress(t, packBytes)
		if place.Offset+place.Length > int64(len(tarBytes)) {
			t.Fatalf("placement for %s exceeds tar length", name)
		}
		got := tarBytes[place.Offset : place.Offset+place.Length]
		if string(got) != content {
			t.Fatalf("DR replay of %s = %q, want %q", name, got, content)
		}
		if blake3Hex(string(got)) != hash {
			t.Fatalf("DR replay of %s does not hash to %s", name, hash)
		}
	}
}

// TestPackedDedupAcrossRuns: content already packed is not re-packed on a
// later run — a new path carrying already-packed content adds no pack, and
// its manifest line still maps onto the existing pack via the earlier map.
func TestPackedDedupAcrossRuns(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "shared-small")
	f.index(t)
	first := f.mustPush(t)
	if m := f.readPlacementMap(t, first.RunID); len(m) != 1 {
		t.Fatalf("first map = %+v, want one entry", m)
	}

	f.write(t, "copy.txt", "shared-small")
	f.index(t)
	rep := f.mustPush(t)
	if rep.Transfer.Transferred != 0 || rep.Transfer.Checked != 1 {
		t.Fatalf("second push transferred=%d checked=%d, want 0/1", rep.Transfer.Transferred, rep.Transfer.Checked)
	}
	if m := f.readPlacementMap(t, rep.RunID); len(m) != 0 {
		t.Fatalf("second map = %+v, want empty (nothing newly packed)", m)
	}
	entries := f.readSegment(t, rep.RunID)
	if len(entries) != 1 || entries[0].Path != "copy.txt" || entries[0].Blake3 != blake3Hex("shared-small") {
		t.Fatalf("second segment = %+v, want copy.txt onto the shared hash", entries)
	}
}

// wantNotPackedRefusal asserts a push refused a root whose history is not
// packed.
func wantNotPackedRefusal(t *testing.T, rep Report, err error) {
	t.Helper()
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not packed") {
		t.Fatalf("push = %v, want the packed-history refusal", err)
	}
	if rep.Status != store.RunStatusRefused {
		t.Fatalf("Status = %q, want refused", rep.Status)
	}
}

// TestPackedWatermarkGuardRefusesContentAddressed: a destination whose last
// success looks content-addressed (a segment but no placement map) is
// refused rather than diffed against the wrong baseline.
func TestPackedWatermarkGuardRefusesContentAddressed(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "tiny")
	f.index(t)
	run := f.seedSuccessfulRun(t)
	f.seedFile(t, "pics", ManifestDirName, fmt.Sprintf("run-%d", run))

	rep, err := f.push(t, Options{})
	wantNotPackedRefusal(t, rep, err)
}

// TestPackedWatermarkGuardRefusesMirror: a mirror-era success (no segment,
// no map, files under the root) is refused too.
func TestPackedWatermarkGuardRefusesMirror(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "tiny")
	f.index(t)
	f.seedSuccessfulRun(t)
	f.seedFile(t, "pics", "a.txt")

	rep, err := f.push(t, Options{})
	wantNotPackedRefusal(t, rep, err)
}

// TestPackedFreshStartOnEmptyRoot is the packed analogue of the F20 fix: a
// prior success recorded under this destination name, but a root holding no
// history, is a fresh start rather than a refusal.
func TestPackedFreshStartOnEmptyRoot(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "tiny")
	f.index(t)
	f.seedSuccessfulRun(t)

	rep := f.mustPush(t)
	if got := f.readPlacementMap(t, rep.RunID); len(got) != 1 {
		t.Fatalf("fresh start placement map = %+v, want the one file", got)
	}
}

// TestPackedDryRunPreview: --dry-run reports the object-vs-pack routing a
// real push would take, without assembling or uploading any pack and without
// writing a runs row.
func TestPackedDryRunPreview(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "16B")
	big := strings.Repeat("B", 64)
	f.write(t, "big.bin", big)      // >= threshold -> object
	f.write(t, "small.txt", "tiny") // < threshold -> pack
	f.index(t)

	rep, err := f.push(t, Options{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v (rep=%+v)", err, rep)
	}
	if rep.RunID != 0 || rep.Status != store.RunStatusSuccess {
		t.Fatalf("rep = run=%d status=%q, want run=0 success", rep.RunID, rep.Status)
	}
	if rep.Verification.Verified() || rep.Verification.Method != VerifyMethodPresenceSize || rep.Verification.Files != 2 {
		t.Fatalf("Verification = %+v, want unverified %q with files=2", rep.Verification, VerifyMethodPresenceSize)
	}
	if rep.Transfer.Transferred != 1 || rep.Transfer.Checked != 0 || rep.Transfer.Bytes != 64 {
		t.Fatalf("object side = %+v, want 1/0/64", rep.Transfer)
	}
	p := rep.PackPreview
	if p.Contents != 1 || p.Bytes != 4 || p.Packs != 1 || p.SizeBand != f.pair.Destination.PackSize {
		t.Fatalf("PackPreview = %+v, want 1 content / 4 bytes / 1 pack / band %d", p, f.pair.Destination.PackSize)
	}
	f.wantNoSyncRuns(t, 0)
	for _, name := range []string{"big.bin", "small.txt"} {
		id := f.row(t, name).ContentID
		if has, _ := f.store.HasRemoteObject(context.Background(), id, "vault"); has {
			t.Fatalf("dry-run recorded a remote object for %s", name)
		}
		if _, err := f.store.GetPackMember(context.Background(), id, "vault"); !store.IsNotFound(err) {
			t.Fatalf("dry-run recorded a pack member for %s", name)
		}
	}
	for _, dir := range []string{ObjectsDirName, PacksDirName} {
		if entries, err := os.ReadDir(f.atDestination(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dry-run wrote under %s/: %v %v", dir, entries, err)
		}
	}
}

func (f *nativeContentFixture) wantNoSyncRuns(t *testing.T, seeded int) {
	t.Helper()
	runs, err := f.store.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	syncRuns := 0
	for _, r := range runs {
		if r.Kind == store.RunKindSync {
			syncRuns++
		}
	}
	if syncRuns != seeded {
		t.Fatalf("sync runs = %d, want %d: a dry run writes none", syncRuns, seeded)
	}
}

// TestPackedDryRunRefusesLayoutFlip: the watermark guard runs in --dry-run
// too, so a mirror-era history is refused in preview exactly as in a real
// push — and the refusal writes no runs row.
func TestPackedDryRunRefusesLayoutFlip(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "tiny")
	f.index(t)
	f.seedSuccessfulRun(t)
	f.seedFile(t, "pics", "a.txt")

	rep, err := f.push(t, Options{DryRun: true})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not packed") {
		t.Fatalf("expected dry-run layout-flip refusal, got %v", err)
	}
	if rep.RunID != 0 {
		t.Fatalf("RunID = %d, want 0 (a refused dry-run writes no runs row)", rep.RunID)
	}
	f.wantNoSyncRuns(t, 1)
}

// TestPackedRefusesReservedVolumeName: a volume named like a destination
// root directory (objects/ or packs/) is refused.
func TestPackedRefusesReservedVolumeName(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	for _, name := range []string{ObjectsDirName, PacksDirName} {
		pair := Pair{
			Volume:      &config.Volume{Name: name, Path: t.TempDir()},
			Destination: f.pair.Destination,
		}
		_, err := RunPair(context.Background(), f.store, Tools{}, pair, Options{})
		if err == nil || !strings.Contains(err.Error(), "collides") {
			t.Fatalf("volume %q: expected collision refusal, got %v", name, err)
		}
	}
}

// dirS3Reader is a test s3ETagReader that scans the fixture's fake packs
// directory and returns a stable composite ETag (<32 hex>-2) per pack file,
// so pack fingerprint capture and verification exercise the S3 multipart
// path with a value only the S3 API surface would expose. Placement maps
// (map-<run>) are skipped, mirroring the production reader's per-file keys.
type dirS3Reader struct{ dir string }

func (r dirS3Reader) objectETags(context.Context) (map[string]string, error) {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return map[string]string{}, nil // dir not created yet: nothing listed
	}
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), "map-") {
			continue
		}
		out[e.Name()] = e.Name()[:32] + "-2"
	}
	return out, nil
}

// s3PackedBlock declares a plain (no-crypt) s3 destination with the packed
// layout; its pack ETag reads are mocked via installS3Reader.
const s3PackedBlock = `[destinations.offsite]
type     = "s3"
provider = "Other"
bucket   = "b"
root     = "data"
layout   = "packed"
pack_threshold = "1MiB"
pack_size      = "512MiB"
zstd_level     = 3
`

// TestPackedFingerprintCaptureS3: on an s3 packed destination the pack
// scan-back fingerprint is the composite ETag read via the S3 API (never
// rclone's md5 slot, blank for a multipart object), recorded verified, and
// the durability vector advances. No rclone hash listing runs.
func TestPackedFingerprintCaptureS3(t *testing.T) {
	f := setupCAFixture(t, s3PackedBlock, "b/data")
	installS3Reader(t, dirS3Reader{dir: f.remotePath(PacksDirName)})
	f.write(t, "small.txt", "tiny")
	f.index(t)
	rep, err := f.sync(t)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if rep.Status != store.RunStatusSuccess || rep.Fingerprints != 1 {
		t.Fatalf("rep = status=%q fingerprints=%d, want success with one pack fingerprint", rep.Status, rep.Fingerprints)
	}
	rp := f.remotePackOf(t)
	if rp.ChecksumAlgo.String != AlgoEtagMD5Composite || !strings.HasSuffix(rp.Checksum.String, "-2") || !rp.VerifiedAtNs.Valid {
		t.Fatalf("remote pack = %+v, want a verified composite-etag fingerprint read via the S3 API", rp)
	}
	if lines := f.captureLines(t); len(lines) != 0 {
		t.Fatalf("s3 pack capture must not run an rclone hash listing:\n%s", strings.Join(lines, "\n"))
	}
	vector, err := f.store.ListDestinationRunIDs(context.Background(), f.volumeID(t), "offsite")
	if err != nil || len(vector) != 1 {
		t.Fatalf("vector = %+v (err=%v), want one component", vector, err)
	}
}

// combinedS3Reader routes object and pack ETag reads to separate directory
// scanners so a mixed-destination verify pass finds both.
type combinedS3Reader struct {
	packs, objects dirS3Reader
}

// installCombinedS3Reader points newS3ETagReader at the right scanner by the
// dirName it is constructed with.
func installCombinedS3Reader(t *testing.T, c combinedS3Reader) {
	t.Helper()
	prev := newS3ETagReader
	newS3ETagReader = func(_ *config.Destination, dirName string) (s3ETagReader, error) {
		if dirName == PacksDirName {
			return c.packs, nil
		}
		return c.objects, nil
	}
	t.Cleanup(func() { newS3ETagReader = prev })
}

// --- pack-assembly unit helpers ---

// writePackSources materialises name->content into a temp dir and returns
// packSource records sorted by hash (the order assembly expects).
func writePackSources(t *testing.T, contents map[string]string) []packSource {
	t.Helper()
	dir := t.TempDir()
	var srcs []packSource
	for name, content := range contents {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := blake3.Sum256([]byte(content))
		key := make([]byte, 32)
		copy(key, sum[:])
		srcs = append(srcs, packSource{blake3: key, size: int64(len(content)), srcPath: p})
	}
	bytesSortSources(srcs)
	return srcs
}

func bytesSortSources(srcs []packSource) {
	for i := 1; i < len(srcs); i++ {
		for j := i; j > 0 && bytes.Compare(srcs[j-1].blake3, srcs[j].blake3) > 0; j-- {
			srcs[j-1], srcs[j] = srcs[j], srcs[j-1]
		}
	}
}

// buildPackBytes assembles one pack from srcs at zstd level 3 into memory,
// returning the pack key and the compressed bytes.
func buildPackBytes(t *testing.T, srcs []packSource) (key, packBytes []byte) {
	t.Helper()
	var buf bytes.Buffer
	pw, err := newPackWriter(&buf, zstdEncoderLevel(3))
	if err != nil {
		t.Fatalf("newPackWriter: %v", err)
	}
	for _, s := range srcs {
		if err := pw.add(s); err != nil {
			t.Fatalf("add %s: %v", s.srcPath, err)
		}
	}
	k, _, _, err := pw.finish()
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	return k, buf.Bytes()
}

func decompress(t *testing.T, compressed []byte) []byte {
	t.Helper()
	zr, err := zstd.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("zstd reader: %v", err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	return out
}

// compress zstd-compresses raw into a single complete frame — the inverse of
// decompress, used to rebuild a pack after tampering with one member's
// uncompressed bytes.
func compress(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatalf("zstd writer: %v", err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("zstd write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zstd close: %v", err)
	}
	return buf.Bytes()
}
