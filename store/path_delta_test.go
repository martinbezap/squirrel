package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// deltaKey flattens a PathDelta to the (path, status) pair assertions
// key on.
type deltaKey struct{ path, status string }

func deltaKeys(delta []PathDelta) []deltaKey {
	out := make([]deltaKey, 0, len(delta))
	for _, d := range delta {
		out = append(out, deltaKey{d.Path, d.Status})
	}
	return out
}

// TestListPathDeltaSince drives one volume through two "sync epochs"
// and checks the delta read returns exactly the rows whose status
// changed after the watermark: the full state at watermark 0, and the
// add/supersede/missing slice after the second index pass.
func TestListPathDeltaSince(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")

	upsert := func(runID int64, path string, digestByte byte) {
		t.Helper()
		if err := s.Upsert(ctx, FileRow{
			VolumeID: vID, Path: path, Blake3: digest(digestByte), SizeBytes: 1,
			MtimeNs: runID, Status: StatusPresent,
			FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: runID,
		}, nil); err != nil {
			t.Fatalf("Upsert %s: %v", path, err)
		}
	}

	finish := func(runID int64) {
		t.Helper()
		if err := s.FinishRun(ctx, runID, RunStatusSuccess, "", 0); err != nil {
			t.Fatalf("FinishRun %d: %v", runID, err)
		}
	}

	r1 := makeRun(t, s, vID)
	upsert(r1, "a.txt", 0xaa)
	upsert(r1, "c.txt", 0xcc)
	finish(r1)

	full, err := s.ListPathDeltaSince(ctx, vID, 0)
	if err != nil {
		t.Fatalf("ListPathDeltaSince(0): %v", err)
	}
	wantFull := []deltaKey{{"a.txt", StatusPresent}, {"c.txt", StatusPresent}}
	if got := deltaKeys(full); len(got) != 2 || got[0] != wantFull[0] || got[1] != wantFull[1] {
		t.Fatalf("full delta = %v, want %v", got, wantFull)
	}

	// Second epoch: a.txt changes content, c.txt disappears, d.txt is
	// new. TouchSeen on the changed rows mirrors what a real index run
	// does for unchanged files (none here beyond the upserts).
	r2 := makeRun(t, s, vID)
	upsert(r2, "a.txt", 0xab)
	upsert(r2, "d.txt", 0xdd)
	if _, err := s.MarkMissing(ctx, vID, r2); err != nil {
		t.Fatalf("MarkMissing: %v", err)
	}
	finish(r2)

	delta, err := s.ListPathDeltaSince(ctx, vID, r1)
	if err != nil {
		t.Fatalf("ListPathDeltaSince(%d): %v", r1, err)
	}
	want := []deltaKey{
		{"a.txt", StatusPresent},
		{"a.txt", StatusSuperseded},
		{"c.txt", StatusMissing},
		{"d.txt", StatusPresent},
	}
	got := deltaKeys(delta)
	if len(got) != len(want) {
		t.Fatalf("delta = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delta[%d] = %v, want %v", i, got[i], want[i])
		}
	}

	// A watermark past every change yields the empty delta.
	empty, err := s.ListPathDeltaSince(ctx, vID, r2)
	if err != nil {
		t.Fatalf("ListPathDeltaSince(%d): %v", r2, err)
	}
	if len(empty) != 0 {
		t.Fatalf("delta past every change = %v, want empty", deltaKeys(empty))
	}
}

// TestListPathDeltaSinceExcludesReservedSubtrees: rows under the
// squirrel-reserved directories never travel to a destination, so they
// surface neither in the manifest delta nor as missing there.
func TestListPathDeltaSinceExcludesReservedSubtrees(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	r1 := makeRun(t, s, vID)

	reserved := []string{
		".squirrel-history/run-1/old.txt",
		".squirrel-conflicts/run-2/x.txt",
		".squirrel-restore-history/run-3/y.txt",
		".squirrel-index/index-snapshot.db",
		".squirrel-staging/run-4/z",
	}
	for i, p := range reserved {
		if err := s.Upsert(ctx, FileRow{
			VolumeID: vID, Path: p, Blake3: digest(byte(0x50 + i)), SizeBytes: 1,
			MtimeNs: 1, Status: StatusPresent,
			FirstSeenRunID: r1, LastSeenRunID: r1, IndexedAtNs: 1,
		}, nil); err != nil {
			t.Fatalf("Upsert %s: %v", p, err)
		}
	}
	if err := s.Upsert(ctx, FileRow{
		VolumeID: vID, Path: "real.txt", Blake3: digest(0x60), SizeBytes: 1,
		MtimeNs: 1, Status: StatusPresent,
		FirstSeenRunID: r1, LastSeenRunID: r1, IndexedAtNs: 1,
	}, nil); err != nil {
		t.Fatalf("Upsert real.txt: %v", err)
	}

	delta, err := s.ListPathDeltaSince(ctx, vID, 0)
	if err != nil {
		t.Fatalf("ListPathDeltaSince: %v", err)
	}
	if len(delta) != 1 || delta[0].Path != "real.txt" {
		t.Fatalf("delta = %v, want only real.txt", deltaKeys(delta))
	}
	missing, err := s.ListContentMissingOnDestination(ctx, vID, "offsite")
	if err != nil {
		t.Fatalf("ListContentMissingOnDestination: %v", err)
	}
	if len(missing) != 1 || missing[0].Path != "real.txt" {
		t.Fatalf("missing = %v, want only real.txt", deltaKeys(missing))
	}
}

// TestListContentMissingOnDestination: an object or a pack recorded on the
// destination holds its content there, fingerprinted or not; an upload to
// another destination does not.
func TestListContentMissingOnDestination(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")
	r1 := makeRun(t, s, vID)
	for i, p := range []string{"a-object", "b-pack", "c-pack-elsewhere", "d-object-elsewhere"} {
		if err := s.Upsert(ctx, FileRow{
			VolumeID: vID, Path: p, Blake3: digest(byte(0x70 + i)), SizeBytes: 1,
			MtimeNs: 1, Status: StatusPresent,
			FirstSeenRunID: r1, LastSeenRunID: r1, IndexedAtNs: 1,
		}, nil); err != nil {
			t.Fatalf("Upsert %s: %v", p, err)
		}
	}
	rows, err := s.ListRestorableContent(ctx, vID)
	if err != nil {
		t.Fatalf("ListRestorableContent: %v", err)
	}
	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: rows[0].ContentID, Destination: "offsite", UploadedRunID: r1}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	if err := s.InsertRemoteObject(ctx, RemoteObject{ContentID: rows[3].ContentID, Destination: "other", UploadedRunID: r1}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	for i, destination := range map[int]string{1: "offsite", 2: "other"} {
		key := digest(byte(0x80 + i))
		if err := s.RecordPack(ctx, PackWrite{
			Pack:    Pack{PackKey: key, SizeBytes: 1, CreatedRunID: r1},
			Members: []PackMember{{ContentID: rows[i].ContentID, ByteLength: 1}},
		}, RemotePack{Destination: destination, UploadedRunID: r1}); err != nil {
			t.Fatalf("RecordPack: %v", err)
		}
	}

	missing, err := s.ListContentMissingOnDestination(ctx, vID, "offsite")
	if err != nil {
		t.Fatalf("ListContentMissingOnDestination: %v", err)
	}
	if got := deltaKeys(missing); len(got) != 2 || got[0].path != "c-pack-elsewhere" || got[1].path != "d-object-elsewhere" {
		t.Fatalf("missing = %v, want the two held only elsewhere", got)
	}
}

// TestLatestSuccessfulSyncRun pins the watermark choice: only a
// status='success' sync of the same (volume, destination) counts —
// failed and partial runs left no confirmed segment, and other
// destinations' successes are someone else's watermark.
func TestLatestSuccessfulSyncRun(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	vID := makeVolume(t, s, "/v")

	if _, err := s.LatestSuccessfulSyncRun(ctx, vID, "offsite", PushToDestination); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want sql.ErrNoRows before any sync", err)
	}

	finish := func(dest, status string) int64 {
		t.Helper()
		id, err := s.BeginRun(ctx, RunKindSync, vID, dest)
		if err != nil {
			t.Fatalf("BeginRun: %v", err)
		}
		if err := s.FinishRun(ctx, id, status, "", 0); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
		return id
	}

	want := finish("offsite", RunStatusSuccess)
	finish("offsite", RunStatusFailed)
	finish("offsite", RunStatusPartial)
	finish("other", RunStatusSuccess)

	got, err := s.LatestSuccessfulSyncRun(ctx, vID, "offsite", PushToDestination)
	if err != nil {
		t.Fatalf("LatestSuccessfulSyncRun: %v", err)
	}
	if got.ID != want {
		t.Fatalf("watermark run = %d, want %d", got.ID, want)
	}
}
