package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

var errRefusedCall = errors.New("refused by the test transport")

// refusingTransport fails the calls refuse selects and passes the rest on.
type refusingTransport struct {
	transport
	refuse func(op, name string) bool
}

func (r refusingTransport) List(ctx context.Context, dir string) ([]entry, error) {
	if r.refuse("list", dir) {
		return nil, errRefusedCall
	}
	return r.transport.List(ctx, dir)
}

func (r refusingTransport) Stat(ctx context.Context, name string) (entry, error) {
	if r.refuse("stat", name) {
		return entry{}, errRefusedCall
	}
	return r.transport.Stat(ctx, name)
}

func (r refusingTransport) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	if r.refuse("get", name) {
		return nil, errRefusedCall
	}
	return r.transport.Get(ctx, name)
}

func (r refusingTransport) Put(ctx context.Context, name string, body io.Reader, mtime time.Time) error {
	if r.refuse("put", name) {
		return errRefusedCall
	}
	return r.transport.Put(ctx, name, body, mtime)
}

func (r refusingTransport) Rename(ctx context.Context, from, to string) error {
	if r.refuse("rename", to) {
		return errRefusedCall
	}
	return r.transport.Rename(ctx, from, to)
}

func (f *nativeContentFixture) pushRefusing(t *testing.T, refuse func(op, name string) bool) (Report, error) {
	t.Helper()
	return f.pushVia(t, func(tr transport) transport { return refusingTransport{transport: tr, refuse: refuse} })
}

func TestObjectPushHappyPath(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.write(t, "b.txt", "beta")
	f.index(t)
	rep := f.mustPush(t)

	if rep.Verification.Verified() || rep.Verification.Method != VerifyMethodPresenceSize {
		t.Fatalf("Verification = %+v, want unverified %q", rep.Verification, VerifyMethodPresenceSize)
	}
	if rep.Verification.Files != 2 || rep.Transfer.Transferred != 2 || rep.Transfer.Checked != 0 || rep.Fingerprints != 2 {
		t.Fatalf("counts = files=%d transferred=%d checked=%d fingerprints=%d, want 2/2/0/2",
			rep.Verification.Files, rep.Transfer.Transferred, rep.Transfer.Checked, rep.Fingerprints)
	}
	if rep.Transfer.Bytes != int64(len("alpha")+len("beta")) {
		t.Fatalf("Bytes = %d, want %d", rep.Transfer.Bytes, len("alpha")+len("beta"))
	}
	for _, content := range []string{"alpha", "beta"} {
		if got, err := os.ReadFile(f.objectPath(content)); err != nil || string(got) != content {
			t.Fatalf("object = %q, %v; want %q", got, err, content)
		}
	}
	entries := f.readSegment(t, rep.RunID)
	if len(entries) != 2 || entries[0].Path != "a.txt" || entries[1].Path != "b.txt" {
		t.Fatalf("segment = %+v, want a.txt and b.txt", entries)
	}
	if entries[0].Blake3 != blake3Hex("alpha") || entries[0].Status != store.StatusPresent || entries[0].SizeBytes != 5 {
		t.Fatalf("segment entry = %+v, want present alpha", entries[0])
	}
	run, err := f.store.GetRun(context.Background(), rep.RunID)
	if err != nil || run.Status != store.RunStatusSuccess || run.FileCount != 2 || !run.Shallow.Valid || !run.Shallow.Bool {
		t.Fatalf("run = %+v, %v; want success file_count=2 shallow=true", run, err)
	}
	obj, ok := f.remoteObject(t, "alpha")
	if !ok || obj.UploadedRunID != rep.RunID || obj.Checksum.String != blake3Hex("alpha") || !obj.VerifiedAtNs.Valid {
		t.Fatalf("remote object = %+v, want the read-back BLAKE3 recorded for run %d", obj, rep.RunID)
	}

	vector := f.vector(t)
	self, err := f.store.GetSelfNode(context.Background())
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	if len(vector) != 1 || vector[0].OriginNodeID != self.ID || vector[0].OriginRunID == 0 {
		t.Fatalf("vector = %+v, want one self component", vector)
	}
	if vector[0].VerifyMethod != VerifyMethodFingerprint || store.ContentVerifiedMethod(vector[0].VerifyMethod) {
		t.Fatalf("verify method = %q, want fingerprint-verified, which is not unconditionally content-verified", vector[0].VerifyMethod)
	}
}

// TestObjectPushUploadsContentOnce: a new path carrying recorded content
// transfers nothing and still lands in the manifest.
func TestObjectPushUploadsContentOnce(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)

	f.write(t, "copy.txt", "alpha")
	f.index(t)
	rep := f.mustPush(t)
	if rep.Transfer.Transferred != 0 || rep.Transfer.Checked != 1 {
		t.Fatalf("transferred=%d checked=%d, want 0/1", rep.Transfer.Transferred, rep.Transfer.Checked)
	}
	entries := f.readSegment(t, rep.RunID)
	if len(entries) != 1 || entries[0].Path != "copy.txt" || entries[0].Blake3 != blake3Hex("alpha") {
		t.Fatalf("segment = %+v, want one copy.txt line", entries)
	}
}

// TestManifestSegmentGolden pins the documented segment format byte for
// byte across an add, a supersede and a missing path.
func TestManifestSegmentGolden(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "v1")
	f.write(t, "c.txt", "cc")
	aOldMtime := f.mtimeNs(t, "a.txt")
	cMtime := f.mtimeNs(t, "c.txt")
	f.index(t)
	f.mustPush(t)

	f.write(t, "a.txt", "v2-longer")
	if err := os.Remove(filepath.Join(f.src, "c.txt")); err != nil {
		t.Fatal(err)
	}
	f.write(t, "d.txt", "dd")
	f.index(t)
	rep := f.mustPush(t)

	line := func(path, content, status string, mtime int64) string {
		return fmt.Sprintf(`{"path":%q,"blake3":%q,"status":%q,"size_bytes":%d,"mtime_ns":%d}`,
			path, blake3Hex(content), status, len(content), mtime)
	}
	want := strings.Join([]string{
		line("a.txt", "v2-longer", store.StatusPresent, f.mtimeNs(t, "a.txt")),
		line("a.txt", "v1", store.StatusSuperseded, aOldMtime),
		line("c.txt", "cc", store.StatusMissing, cMtime),
		line("d.txt", "dd", store.StatusPresent, f.mtimeNs(t, "d.txt")),
	}, "\n") + "\n"
	got, err := os.ReadFile(f.segmentPath("pics", rep.RunID))
	if err != nil || string(got) != want {
		t.Fatalf("segment = %v\n%s\nwant\n%s", err, got, want)
	}
}

// TestObjectFailureIsTransactional: when an object fails to land, no
// segment is written, the run fails, nothing is recorded and the vector
// stays put.
func TestObjectFailureIsTransactional(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)

	rep, err := f.pushRefusing(t, func(op, name string) bool {
		return op == "rename" && strings.HasPrefix(name, ObjectsDirName+"/")
	})
	if err == nil || !strings.Contains(err.Error(), "did not advance") || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want the transactional-landing failure", rep.Status, err)
	}
	if _, err := os.Stat(f.segmentPath("pics", rep.RunID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("manifest segment written despite the object failure: %v", err)
	}
	run, err := f.store.GetRun(context.Background(), rep.RunID)
	if err != nil || run.Status != store.RunStatusFailed || !run.Error.Valid {
		t.Fatalf("run = %+v, %v; want failed with a message", run, err)
	}
	if _, recorded := f.remoteObject(t, "alpha"); recorded {
		t.Fatal("failed upload was recorded")
	}
	if vector := f.vector(t); len(vector) != 0 {
		t.Fatalf("vector = %+v, want empty", vector)
	}
}

// TestSegmentFailureThenRecovery: a failed segment keeps the vector put
// although every object landed, and the retry transfers nothing.
func TestSegmentFailureThenRecovery(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)

	rep, err := f.pushRefusing(t, func(op, name string) bool {
		return op == "rename" && strings.HasPrefix(name, "pics/"+ManifestDirName+"/")
	})
	if err == nil || !strings.Contains(err.Error(), "manifest segment") || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want the segment failure", rep.Status, err)
	}
	if _, err := os.Stat(f.objectPath("alpha")); err != nil {
		t.Fatalf("the object should have landed before the segment failed: %v", err)
	}
	if vector := f.vector(t); len(vector) != 0 {
		t.Fatalf("vector = %+v, want empty after the segment failure", vector)
	}

	retry := f.mustPush(t)
	if retry.Transfer.Transferred != 0 || retry.Transfer.Checked != 1 {
		t.Fatalf("retry transferred=%d checked=%d, want 0/1", retry.Transfer.Transferred, retry.Transfer.Checked)
	}
	if entries := f.readSegment(t, retry.RunID); len(entries) != 1 || entries[0].Path != "a.txt" {
		t.Fatalf("retry segment = %+v, want the a.txt line", entries)
	}
	if vector := f.vector(t); len(vector) != 1 {
		t.Fatalf("vector = %+v, want one component after recovery", vector)
	}
}

// TestEmptyDeltaStillLandsSegment: an unchanged volume writes an empty
// segment, the landing evidence the next watermark check looks for.
func TestEmptyDeltaStillLandsSegment(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	rep := f.mustPush(t)
	if rep.Verification.Files != 0 {
		t.Fatalf("files = %d, want an empty delta", rep.Verification.Files)
	}
	if data, err := os.ReadFile(f.segmentPath("pics", rep.RunID)); err != nil || len(data) != 0 {
		t.Fatalf("segment = %q, %v; want it present and empty", data, err)
	}
}

// TestContentPushReservedDirsStayHome: indexed rows under a reserved sync
// directory get no object and no manifest line, and the push names the
// directory.
func TestContentPushReservedDirsStayHome(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.write(t, HistoryDirName+"/secret.txt", "do-not-upload")
	f.write(t, IndexDirName+"/stale.db", "stale-snapshot")
	f.index(t)
	rep := f.mustPush(t)
	if entries := f.readSegment(t, rep.RunID); len(entries) != 1 || entries[0].Path != "a.txt" {
		t.Fatalf("segment = %+v, want only a.txt", entries)
	}
	for _, content := range []string{"do-not-upload", "stale-snapshot"} {
		if _, err := os.Stat(f.objectPath(content)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("reserved content %q was uploaded as an object: %v", content, err)
		}
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), HistoryDirName) {
		t.Fatalf("warnings = %v, want one naming %s", rep.Warnings, HistoryDirName)
	}
}

// TestLayoutGuardSurfacesAListingFailure: a root that cannot be listed is
// never taken for an empty one, which would be a fresh start over a history
// that left no evidence.
func TestLayoutGuardSurfacesAListingFailure(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.seedSuccessfulRun(t)

	rep, err := f.pushRefusing(t, func(op, _ string) bool { return op == "list" })
	if !errors.Is(err, errRefusedCall) || rep.Status == store.RunStatusSuccess {
		t.Fatalf("push = status=%q err=%v, want the listing failure", rep.Status, err)
	}
	if _, err := os.Stat(f.objectPath("alpha")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the push wrote over a root it could not list: %v", err)
	}
}

// TestContentDryRunSkipsRecorded: a dry run counts content the destination
// holds as skipped.
func TestContentDryRunSkipsRecorded(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)

	f.write(t, "copy.txt", "alpha")
	f.write(t, "b.txt", "beta")
	f.index(t)
	rep, err := f.push(t, Options{DryRun: true})
	if err != nil || rep.RunID != 0 {
		t.Fatalf("dry run = run=%d, %v", rep.RunID, err)
	}
	if rep.Transfer.Transferred != 1 || rep.Transfer.Checked != 1 || rep.Transfer.Bytes != int64(len("beta")) {
		t.Fatalf("objects=%d skipped=%d bytes=%d, want 1/1/%d", rep.Transfer.Transferred, rep.Transfer.Checked, rep.Transfer.Bytes, len("beta"))
	}
}

// TestContentPushCrossVolumeDedup: objects/ is shared by every volume, so a
// second volume holding recorded content uploads nothing and its manifest
// maps onto the shared object.
func TestContentPushCrossVolumeDedup(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "shared-bytes")
	f.index(t)
	f.mustPush(t)

	docs := &config.Volume{Name: "docs", Path: t.TempDir()}
	if err := os.WriteFile(filepath.Join(docs.Path, "report.txt"), []byte("shared-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Index(context.Background(), f.store, docs.Path, index.Options{Name: "docs"}); err != nil {
		t.Fatalf("index docs: %v", err)
	}
	if err := os.Mkdir(f.atDestination("docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := volmark.Write(f.atDestination("docs"), volmark.Marker{Volume: "docs"}); err != nil {
		t.Fatal(err)
	}
	rep, err := RunPair(context.Background(), f.store, nil, Pair{Volume: docs, Destination: f.pair.Destination}, Options{})
	if err != nil {
		t.Fatalf("docs push: %v", err)
	}
	if rep.Transfer.Transferred != 0 || rep.Transfer.Checked != 1 {
		t.Fatalf("docs transferred=%d checked=%d, want 0/1", rep.Transfer.Transferred, rep.Transfer.Checked)
	}
	data, err := os.ReadFile(f.segmentPath("docs", rep.RunID))
	if err != nil || !strings.Contains(string(data), blake3Hex("shared-bytes")) || !strings.Contains(string(data), "report.txt") {
		t.Fatalf("docs segment = %q, %v; want report.txt on the shared object", data, err)
	}
}
