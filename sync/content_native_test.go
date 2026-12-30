package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// nativeContentFixture is one volume, "pics", pushed to a packed
// destination, "vault": a directory on
// this machine, or one an in-process sftp server serves. dst is where the
// destination's bytes land on this machine either way.
type nativeContentFixture struct {
	store *store.Store
	pair  Pair
	src   string
	dst   string
}

// contentBackend is where a native content fixture's destination lives.
type contentBackend struct {
	name     string
	settings func(t *testing.T, dst string) string
}

var (
	localContent = contentBackend{"local", func(_ *testing.T, dst string) string {
		return fmt.Sprintf("type = \"local\"\nroot = %q\n", dst)
	}}
	// sftpContent runs sha256sum, as an OpenSSH host does.
	sftpContent = contentBackend{"sftp", func(t *testing.T, dst string) string {
		return sftpSettings(t, dst, map[string]string{"sha256sum": "sha256"})
	}}
	// sftpContentNoPrograms runs no programs, the cloudbox shape.
	sftpContentNoPrograms = contentBackend{"sftp without programs", func(t *testing.T, dst string) string {
		return sftpSettings(t, dst, nil)
	}}
	contentBackends = []contentBackend{localContent, sftpContent}
	// contentThresholds are the pack thresholds that split a push's content
	// both ways: every file its own object, or the small ones in packs.
	contentThresholds = []string{"1B", "8B"}
)

// setupNativeContentFixture declares vault on b, packing content under
// threshold. The destination root exists and carries the volume marker.
func setupNativeContentFixture(t *testing.T, b contentBackend, threshold string) *nativeContentFixture {
	t.Helper()
	root := t.TempDir()
	f := &nativeContentFixture{src: filepath.Join(root, "src"), dst: filepath.Join(root, "vault")}
	for _, d := range []string{f.src, filepath.Join(f.dst, "pics")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := volmark.Write(filepath.Join(f.dst, "pics"), volmark.Marker{Volume: "pics"}); err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	s, err := openFreshStore(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	f.store = s
	body := "[destinations.vault]\n" + b.settings(t, f.dst) + "layout = \"packed\"\n"
	body += "\n[volumes.pics]\npath = \"" + f.src + "\"\nsync_to = [\"vault\"]\n"
	cfgPath := filepath.Join(root, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	f.pair = Pair{Volume: cfg.Volumes["pics"], Destination: cfg.Destinations["vault"]}
	packsBelow(t, f.pair.Destination, threshold)
	return f
}

// packsBelow lowers the size under which dest packs a file, so a small file can
// be an object of its own.
func packsBelow(t *testing.T, dest *config.Destination, size string) {
	t.Helper()
	bytes, err := humanize.ParseBytes(size)
	if err != nil {
		t.Fatalf("size %q: %v", size, err)
	}
	dest.PackThreshold = int64(bytes)
}

func (f *nativeContentFixture) write(t *testing.T, rel, body string) {
	t.Helper()
	p := filepath.Join(f.src, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *nativeContentFixture) index(t *testing.T) {
	t.Helper()
	if _, err := index.Index(context.Background(), f.store, f.src, index.Options{Name: "pics"}); err != nil {
		t.Fatalf("index: %v", err)
	}
}

// push runs one push.
func (f *nativeContentFixture) push(t *testing.T, opts Options) (Report, error) {
	t.Helper()
	return RunPair(context.Background(), f.store, nil, f.pair, opts)
}

func (f *nativeContentFixture) mustPush(t *testing.T) Report {
	t.Helper()
	rep, err := f.push(t, Options{})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}
	return rep
}

// pushCrashing runs one push whose transport crashes, as mode says, at the
// first call crashAt selects.
func (f *nativeContentFixture) pushCrashing(t *testing.T, crashAt func(transportCall) bool, mode crashMode) (Report, error) {
	t.Helper()
	return f.pushVia(t, func(tr transport) transport {
		return &faultTransport{transport: tr, crashAt: crashAt, mode: mode}
	})
}

// pushCuttingPower runs one push that loses power at the first call
// crashAt selects, before or after it as mode says, keeping the oldest
// keep(n) of the n calls no Flush covered.
func (f *nativeContentFixture) pushCuttingPower(t *testing.T, crashAt func(transportCall) bool, mode crashMode, keep func(int) int) (Report, error) {
	t.Helper()
	return f.pushVia(t, func(tr transport) transport {
		return &faultTransport{transport: tr, crashAt: crashAt, mode: mode, powerCut: true, keep: keep}
	})
}

// oneAtATime makes the fixture's pushes land one artifact at a time, so
// their transport calls come in the same order on every push.
func (f *nativeContentFixture) oneAtATime() { f.pair.Destination.Concurrency = 1 }

// pushVia runs one push through wrap's transport.
func (f *nativeContentFixture) pushVia(t *testing.T, wrap func(transport) transport) (Report, error) {
	t.Helper()
	return f.pushViaWith(t, Options{}, wrap)
}

func (f *nativeContentFixture) pushViaWith(t *testing.T, opts Options, wrap func(transport) transport) (Report, error) {
	t.Helper()
	h, err := HandlerFor(f.store, nil, f.pair)
	if err != nil {
		t.Fatalf("HandlerFor: %v", err)
	}
	root := h.(*packedHandler).art.destinationRoot
	root.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
		raw, err := openDestinationTransport(ctx, d)
		if err != nil {
			return nil, err
		}
		return wrap(raw), nil
	}
	return h.Push(context.Background(), opts)
}

func (f *nativeContentFixture) objectPath(body string) string {
	return filepath.Join(f.dst, ObjectsDirName, blake3Hex(body))
}

func (f *nativeContentFixture) remoteObject(t *testing.T, body string) (store.RemoteObject, bool) {
	t.Helper()
	ctx := context.Background()
	v, err := f.store.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	present, err := f.store.ListRestorableContent(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range present {
		if hex.EncodeToString(d.Blake3) == blake3Hex(body) {
			obj, err := f.store.GetRemoteObject(ctx, d.ContentID, "vault")
			return obj, err == nil
		}
	}
	t.Fatalf("no present content holds %q", body)
	return store.RemoteObject{}, false
}

// wantFingerprint is what a native push records for body's bytes on b: the
// BLAKE3 a local read-back confirmed, or the server's sha256.
func wantFingerprint(b contentBackend, body string) (string, string) {
	if b.name == localContent.name {
		return store.ChecksumAlgoBlake3, blake3Hex(body)
	}
	sum := sha256.Sum256([]byte(body))
	return "sha256", hex.EncodeToString(sum[:])
}

// TestNativeContentPush: a push lands objects alone or with packs, to a
// local disk and to an sftp server. Every artifact lands
// at its name with its bytes, records the fingerprint its landing confirmed
// — a read-back BLAKE3 locally, the server's sha256 over sftp — and the
// vector advances as fingerprint-verified. The next push clears the first
// run's staging.
func TestNativeContentPush(t *testing.T) {
	for _, b := range contentBackends {
		for _, threshold := range contentThresholds {
			t.Run(b.name+"/"+threshold, func(t *testing.T) {
				f := setupNativeContentFixture(t, b, threshold)
				f.write(t, "a.txt", "alpha")
				f.write(t, "big.txt", "a larger file")
				f.index(t)
				first := f.mustPush(t)

				if got, err := os.ReadFile(f.objectPath("a larger file")); err != nil || string(got) != "a larger file" {
					t.Fatalf("object = %q, %v", got, err)
				}
				obj, ok := f.remoteObject(t, "a larger file")
				algo, value := wantFingerprint(b, "a larger file")
				if !ok || obj.ChecksumAlgo.String != algo || obj.Checksum.String != value || !obj.VerifiedAtNs.Valid {
					t.Fatalf("remote object = %+v, want %s %s recorded at landing", obj, algo, value)
				}
				segment := filepath.Join(f.dst, "pics", ManifestDirName, fmt.Sprintf("run-%d", first.RunID))
				if _, err := os.Stat(segment); err != nil {
					t.Fatalf("manifest segment: %v", err)
				}
				if _, err := os.Stat(filepath.Join(f.dst, PacksDirName, fmt.Sprintf("map-%d", first.RunID))); err != nil {
					t.Fatalf("placement map: %v", err)
				}
				if _, err := os.Stat(f.objectPath("alpha")); (err == nil) != (threshold == "1B") {
					t.Fatalf("pack threshold %s: object for the small file: %v", threshold, err)
				}
				if comps := volumeComponents(t, f.store, "pics", "vault"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodFingerprint {
					t.Fatalf("vector = %+v, want one fingerprint-verified component", comps)
				}

				f.mustPush(t)
				if _, err := os.Stat(filepath.Join(f.dst, stagingName("pics", first.RunID, ""))); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the next push left the first run's staging: %v", err)
				}
			})
		}
	}
}

// stallingPuts holds the nth Put into staging, and every one after it,
// until release is closed.
type stallingPuts struct {
	transport
	n       int32
	seen    *atomic.Int32
	release chan struct{}
}

func (s stallingPuts) Put(ctx context.Context, name string, r io.Reader, mtime time.Time) error {
	if strings.Contains(name, "/"+StagingDirName+"/run-") && s.seen.Add(1) >= s.n {
		<-s.release
	}
	return s.transport.Put(ctx, name, r, mtime)
}

// TestNativeContentStallRecordsOnlyWhatLanded: a packed push
// whose transport stalls halfway through a batch records no object it did
// not land and flush, so the push after the stall clears lands the rest.
func TestNativeContentStallRecordsOnlyWhatLanded(t *testing.T) {
	f := setupNativeContentFixture(t, contentBackends[0], "1B")
	f.oneAtATime()
	bodies := []string{"one", "two", "three", "four", "five"}
	for _, b := range bodies {
		f.write(t, b+".txt", b)
	}
	f.index(t)
	h, err := HandlerFor(f.store, nil, f.pair)
	if err != nil {
		t.Fatal(err)
	}
	root := h.(*packedHandler).art.destinationRoot
	release := make(chan struct{})
	root.stallTimeout = 50 * time.Millisecond
	root.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
		raw, err := openDestinationTransport(ctx, d)
		return stallingPuts{transport: raw, n: 3, seen: new(atomic.Int32), release: release}, err
	}
	rep, err := h.Push(context.Background(), Options{})
	if err == nil || len(rep.Transfer.FailedFiles) == 0 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, errTransportStalled.Error()) {
		t.Fatalf("stalled push = %v, failures %+v; want it failed on the stall", err, rep.Transfer.FailedFiles)
	}
	for _, b := range bodies {
		if _, recorded := f.remoteObject(t, b); recorded {
			if _, err := os.Stat(f.objectPath(b)); err != nil {
				t.Errorf("object %q is recorded but not at its name: %v", b, err)
			}
		}
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for stalledCounter("vault").Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	f.mustPush(t)
	f.checkArtifactsVouch(t)
	for _, b := range bodies {
		if _, recorded := f.remoteObject(t, b); !recorded {
			t.Errorf("object %q not recorded after the push that followed the stall", b)
		}
	}
}

// TestNativeContentWithoutServerHash: an sftp server that runs no programs
// still takes every artifact, whole, but fingerprints nothing: the objects
// stay pending with a warning and the vector is not advanced.
func TestNativeContentWithoutServerHash(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContentNoPrograms, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	rep := f.mustPush(t)
	if obj, ok := f.remoteObject(t, "alpha"); !ok || obj.Checksum.Valid {
		t.Fatalf("remote object = %+v, want recorded with a pending fingerprint", obj)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "without a fingerprint") {
		t.Fatalf("warnings = %v, want the pending fingerprints named", rep.Warnings)
	}
	comps := volumeComponents(t, f.store, "pics", "vault")
	if len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodPresenceSize {
		t.Fatalf("vector = %+v, want presence+size while a fingerprint is pending", comps)
	}
	if n := f.eligible(t); n != 0 {
		t.Errorf("offload preview counts %d file(s) as safe, want none", n)
	}
}

// TestNativeContentAdoptsAnArtifactItAlreadyLanded: a push that crashed
// between landing an object and recording it leaves the object at its
// name. The next push finds it there, confirms its bytes, and records it
// instead of replacing it.
func TestNativeContentAdoptsAnArtifactItAlreadyLanded(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "1B")
			f.write(t, "a.txt", "alpha")
			f.index(t)
			if _, err := f.pushCrashing(t, func(c transportCall) bool {
				return c.op == "rename" && strings.HasPrefix(c.to, ObjectsDirName+"/")
			}, crashAfter); err == nil {
				t.Fatal("the crashing push succeeded")
			}
			if _, err := os.Stat(f.objectPath("alpha")); err != nil {
				t.Fatalf("the crash left no object: %v", err)
			}
			if _, ok := f.remoteObject(t, "alpha"); ok {
				t.Fatal("the crashed push recorded the object")
			}

			f.mustPush(t)
			obj, ok := f.remoteObject(t, "alpha")
			algo, value := wantFingerprint(b, "alpha")
			if !ok || obj.ChecksumAlgo.String != algo || obj.Checksum.String != value {
				t.Fatalf("remote object = %+v, want the landed object adopted with %s %s", obj, algo, value)
			}
		})
	}
}

// TestNativeContentRefusesOtherBytesAtAnArtifactName: bytes squirrel did
// not record sitting at an object's name are never replaced: the object
// fails, the push fails before its segment, and the bytes stay.
func TestNativeContentRefusesOtherBytesAtAnArtifactName(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	if err := os.MkdirAll(filepath.Join(f.dst, ObjectsDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.objectPath("alpha"), []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := f.push(t, Options{})
	if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, errReadBackMismatch.Error()) {
		t.Fatalf("push: err=%v failed=%+v, want the object refused as other bytes", err, rep.Transfer.FailedFiles)
	}
	if got, _ := os.ReadFile(f.objectPath("alpha")); string(got) != "other" {
		t.Fatalf("object = %q, want the bytes that were there left alone", got)
	}
	if _, ok := f.remoteObject(t, "alpha"); ok {
		t.Fatal("the refused object was recorded")
	}
}

// TestPackedResetRefusesADamagedObject: an object damaged without a change of
// size or modification time is never recorded as sound. The sync after a reset
// fails on it by name, and once it is removed the next sync lands the source
// bytes again.
func TestPackedResetRefusesADamagedObject(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "16B")
			content := strings.Repeat("B", 64)
			f.write(t, "big.bin", content)
			f.index(t)
			f.mustPush(t)
			damageInPlace(t, f.objectPath(content))
			if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
				t.Fatalf("ResetDestination: %v", err)
			}

			rep, err := f.push(t, Options{})
			if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, errReadBackMismatch.Error()) {
				t.Fatalf("push: err=%v failed=%+v, want the damaged object refused", err, rep.Transfer.FailedFiles)
			}
			if _, ok := f.remoteObject(t, content); ok || len(f.vector(t)) != 0 {
				t.Fatalf("the damaged object was recorded: record=%t vector=%+v", ok, f.vector(t))
			}
			if err := os.Remove(f.objectPath(content)); err != nil {
				t.Fatal(err)
			}
			f.mustPush(t)
			if got, err := os.ReadFile(f.objectPath(content)); err != nil || string(got) != content {
				t.Fatalf("object after the sync = %q, %v; want the source bytes", got, err)
			}
		})
	}
}

// TestPackedKeptRootIsRecordedAndVerifiedAfterAReset: the first sync after a
// reset that left the root as it was records every present file again, and
// verify checks every record.
func TestPackedKeptRootIsRecordedAndVerifiedAfterAReset(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		for _, b := range contentBackends {
			t.Run(fmt.Sprintf("%s/encrypted=%t", b.name, encrypted), func(t *testing.T) {
				f := setupNativeContentFixture(t, b, encryptedThreshold)
				if encrypted {
					f.encrypt(t)
				}
				writeEncryptedContent(t, f)
				f.mustInit(t)
				if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
					t.Fatalf("ResetDestination: %v", err)
				}
				f.write(t, "new.txt", "new since the reset")
				f.index(t)
				f.mustPush(t)

				missing, err := f.store.ListContentMissingOnDestination(context.Background(), f.volumeID(t), "vault")
				if err != nil || len(missing) != 0 {
					t.Fatalf("files without a record: %+v, %v", missing, err)
				}
				rep := f.verify(t)
				if !rep.Clean() || rep.Objects != 1 || rep.Verified != 1 || rep.Packs != 1 || rep.PacksVerified != 1 {
					t.Fatalf("verify = %+v, want the object and the pack checked", rep)
				}
			})
		}
	}
}

// damageInPlace overwrites the file at path with other bytes of the same
// size, keeping its modification time.
func damageInPlace(t *testing.T, path string) {
	t.Helper()
	landed, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", int(landed.Size()))), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, landed.ModTime(), landed.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// TestNativeContentMarkerGate: a native content destination is gated on
// its volume marker, as a native mirror is, and --init writes it through
// the transport. On a local disk --init also creates a missing root.
func TestNativeContentMarkerGate(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "8B")
			bare := filepath.Join(f.dst, "pics")
			if b.name == localContent.name {
				bare = f.dst
			}
			if err := os.RemoveAll(bare); err != nil {
				t.Fatal(err)
			}
			f.write(t, "a.txt", "alpha")
			f.index(t)
			fresh := f.entriesAtDestination(t)
			_, _ = f.push(t, Options{DryRun: true})
			rep, err := f.push(t, Options{})
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "--init") {
				t.Fatalf("push without a marker = %v, want a refusal naming --init", err)
			}
			if rep.Status != store.RunStatusRefused || rep.RunID == 0 || rep.Transfer.DisplayErrors() != 1 {
				t.Fatalf("report = status=%q run=%d errors=%d, want a recorded refusal", rep.Status, rep.RunID, rep.Transfer.DisplayErrors())
			}
			if after := f.entriesAtDestination(t); !slices.Equal(after, fresh) {
				t.Fatalf("a dry run and a refused push wrote to the fresh root: %v", after)
			}
			f.wantRefusedRuns(t, 1)
			if rep, err := f.push(t, Options{Init: true}); err != nil || rep.Status != store.RunStatusSuccess {
				t.Fatalf("--init push: status=%q err=%v", rep.Status, err)
			}
			data, err := os.ReadFile(filepath.Join(f.dst, "pics", volmark.MarkerName))
			if err != nil {
				t.Fatalf("marker after --init: %v", err)
			}
			if m, err := volmark.Parse(data); err != nil || m.Volume != "pics" || m.Node == "" {
				t.Fatalf("marker = %+v, %v; want volume pics and the writing node", m, err)
			}
			f.mustPush(t)
		})
	}
}

// TestNativeContentMissingSourceFails: a push whose source directory is gone
// fails and leaves the durability vector where it was.
func TestNativeContentMissingSourceFails(t *testing.T) {
	for name, threshold := range map[string]string{"objects": "1B", "packs": "1MiB"} {
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, threshold)
			f.write(t, "a.txt", "alpha")
			f.index(t)
			if err := os.RemoveAll(f.src); err != nil {
				t.Fatal(err)
			}
			rep, err := f.push(t, Options{})
			if err == nil || rep.Status != store.RunStatusFailed {
				t.Fatalf("push = status=%q err=%v, want a failed push", rep.Status, err)
			}
			if vector := f.vector(t); len(vector) != 0 {
				t.Fatalf("vector = %+v, want empty", vector)
			}
		})
	}
}

// TestNativeContentDriftLeavesNothingAtTheName: a source whose bytes
// drifted from their indexed hash is refused after staging; nothing lands
// at the object's name, and the next push clears the staged copy and lands
// the honest bytes.
func TestNativeContentDriftLeavesNothingAtTheName(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	src := filepath.Join(f.src, "a.txt")
	fi, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "a.txt", "ALPHA")
	if err := os.Chtimes(src, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	rep, err := f.push(t, Options{})
	if err == nil || !strings.Contains(err.Error(), "drifting") || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want a drift refusal", rep.Status, err)
	}
	if rep.Transfer.Transferred != 0 || rep.Transfer.Errors != 0 || !strings.Contains(strings.Join(rep.Warnings, "\n"), "drifted") {
		t.Fatalf("counts = %+v warnings=%v, want a drift advisory and no transfer error", rep.Transfer, rep.Warnings)
	}
	if _, recorded := f.remoteObject(t, "alpha"); recorded {
		t.Fatal("the drifted object was recorded")
	}
	if _, err := os.Stat(f.segmentPath("pics", rep.RunID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest segment written despite a refused object: %v", err)
	}
	if vector := f.vector(t); len(vector) != 0 {
		t.Fatalf("vector = %+v, want empty after a refused object", vector)
	}
	if _, err := os.Stat(f.objectPath("alpha")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("drifted bytes reached the object name: %v", err)
	}
	f.write(t, "a.txt", "alpha")
	if err := os.Chtimes(src, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if retry := f.mustPush(t); retry.Transfer.Transferred != 1 {
		t.Fatalf("retry transferred = %d, want the honest bytes uploaded", retry.Transfer.Transferred)
	}
	if _, recorded := f.remoteObject(t, "alpha"); !recorded {
		t.Fatal("the honest re-upload was not recorded")
	}
	if got, _ := os.ReadFile(f.objectPath("alpha")); string(got) != "alpha" {
		t.Fatalf("object = %q, want the honest bytes", got)
	}
	if _, err := os.Stat(filepath.Join(f.dst, stagingName("pics", rep.RunID, ""))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the drifted run's staging is still there: %v", err)
	}
}

// TestNativeContentRestore: a packed destination restores from a local disk
// and from an sftp server, every byte re-hashed on the way down.
func TestNativeContentRestore(t *testing.T) {
	for _, b := range contentBackends {
		for _, threshold := range contentThresholds {
			t.Run(b.name+"/"+threshold, func(t *testing.T) {
				f := setupNativeContentFixture(t, b, threshold)
				f.write(t, "a.txt", "alpha")
				f.write(t, "2024/big.txt", "a larger file")
				f.index(t)
				f.mustPush(t)
				to := t.TempDir()
				rep, err := Restore(context.Background(), f.store, f.pair.Volume, f.pair.Destination, RestoreOptions{ToPath: to})
				if err != nil || rep.Status != store.RunStatusSuccess {
					t.Fatalf("restore: status=%q err=%v", rep.Status, err)
				}
				for rel, want := range map[string]string{"a.txt": "alpha", "2024/big.txt": "a larger file"} {
					if got, err := os.ReadFile(filepath.Join(to, filepath.FromSlash(rel))); err != nil || string(got) != want {
						t.Fatalf("%s = %q, %v; want %q", rel, got, err, want)
					}
				}
			})
		}
	}
}

// TestNativeContentRideAlongAndRecover: a native content push rides the
// index snapshot along through the transport, and recover's discovery lists
// and fetches it.
func TestNativeContentRideAlongAndRecover(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "1B")
			f.write(t, "a.txt", "alpha")
			f.index(t)
			sn := NewSnapshotter(f.store, SnapshotConfig{Dir: t.TempDir(), Keep: 7, CloudKeep: 7})
			rep, err := f.push(t, Options{Snapshot: sn})
			if err != nil || rep.SnapshotErr != nil {
				t.Fatalf("push: err=%v snapshot=%v", err, rep.SnapshotErr)
			}
			ctx := context.Background()
			snaps, err := DiscoverIndexSnapshots(ctx, f.pair.Destination, []string{"pics"})
			if err != nil || len(snaps) != 1 || snaps[0].RunID != rep.RunID {
				t.Fatalf("snapshots = %+v, %v; want run %d's", snaps, err, rep.RunID)
			}
			local := filepath.Join(t.TempDir(), "index.db")
			if err := FetchIndexSnapshot(ctx, f.pair.Destination, snaps[0], local); err != nil {
				t.Fatalf("FetchIndexSnapshot: %v", err)
			}
		})
	}
}

func (f *nativeContentFixture) verify(t *testing.T) RemoteVerifyReport {
	t.Helper()
	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err != nil {
		t.Fatalf("VerifyRemote: %v", err)
	}
	return rep
}

// TestNativeContentVerify: verify re-reads a native content
// destination through the transport — BLAKE3 against the content hash or
// pack key on a local disk, the server's hash command over sftp — and
// finds an artifact changed in place or gone.
func TestNativeContentVerify(t *testing.T) {
	for _, b := range contentBackends {
		for _, threshold := range contentThresholds {
			t.Run(b.name+"/"+threshold, func(t *testing.T) {
				f := setupNativeContentFixture(t, b, threshold)
				f.write(t, "a.txt", "alpha")
				f.write(t, "big.txt", "a larger file")
				f.write(t, "gone.txt", "gone, soon")
				f.index(t)
				f.mustPush(t)
				rep := f.verify(t)
				objects, packs := 3, 0
				if threshold == "8B" {
					objects, packs = 2, 1
				}
				if !rep.Clean() || rep.Verified != objects || rep.PacksVerified != packs {
					t.Fatalf("rep = %+v, want a clean pass re-confirming every artifact", rep)
				}

				if err := os.WriteFile(f.objectPath("a larger file"), []byte("A LARGER FILE"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(f.objectPath("gone, soon")); err != nil {
					t.Fatal(err)
				}
				f.flipPack(t)
				rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
				if err != nil || len(rep.Mismatched) != 1 || len(rep.Missing) != 1 || len(rep.PackMismatched) != packs || !rep.AlarmRaised {
					t.Fatalf("rep = %+v, %v; want one object changed, one gone, every pack changed, and the alarm raised", rep, err)
				}
			})
		}
	}
}

// flipPack changes the first byte of every pack in place.
func (f *nativeContentFixture) flipPack(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.dst, PacksDirName))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), packMapPrefix) {
			continue
		}
		p := filepath.Join(f.dst, PacksDirName, e.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		b[0] ^= 0xff
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestNativeContentVerifyWithoutAServerHash: over sftp, an artifact the
// server cannot hash this pass, for having lost its command, is neither
// re-confirmed nor a finding.
func TestNativeContentVerifyWithoutAServerHash(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	f.pointsAt(t, startSFTPServer(t))
	rep := f.verify(t)
	if !rep.Clean() || rep.Unchecked != 1 || rep.Verified != 0 || rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the object left unchecked and no alarm", rep)
	}
}

// TestChecksumsSkipARecordUnderAnotherHash: a file recorded under a hash
// squirrel no longer computes gets no checksum at all, so a pass leaves its
// record unchecked instead of finding a mismatch.
func TestChecksumsSkipARecordUnderAnotherHash(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "1B")
			c := transportChecksums{dest: f.pair.Destination}
			for _, recorded := range []string{"md5", "sha1"} {
				hashes, err := c.hash(context.Background(), "objects/x", recorded)
				if err != nil || hashes != nil {
					t.Errorf("hash of a %s record = %v, %v; want none", recorded, hashes, err)
				}
			}
		})
	}
}

// TestNativeContentVerifyRefusesAnUnmountedRoot: a native content root
// without its volume markers fails the pass instead of reporting every
// object missing.
func TestNativeContentVerifyRefusesAnUnmountedRoot(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	entries, err := os.ReadDir(f.dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(f.dst, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err == nil || !strings.Contains(err.Error(), "nothing was checked") || rep.AlarmRaised {
		t.Fatalf("VerifyRemote = %+v, %v; want the pass refused without an alarm", rep, err)
	}
}
