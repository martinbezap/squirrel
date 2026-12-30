package store

import (
	"bytes"
	"context"
	"database/sql"
	"slices"
	"testing"
)

type agreedFixture struct {
	*Store
	peer  Peer
	other Peer
	run   int64
}

func newAgreedFixture(t *testing.T) agreedFixture {
	t.Helper()
	s := openTestStore(t)
	vol := makeVolume(t, s, "/v")
	f := agreedFixture{Store: s}
	for name, peer := range map[string]*Peer{"hub": &f.peer, "vault": &f.other} {
		node, err := s.CreateNode(t.Context(), name, "peer://"+name)
		if err != nil {
			t.Fatal(err)
		}
		*peer = Peer{NodeID: node.ID, VolumeID: vol}
	}
	run, _, err := s.BeginSyncRunIfClear(t.Context(), SyncRunSpec{
		VolumeID: vol, Destination: "hub", PeerNodeID: sql.NullInt64{Int64: f.peer.NodeID, Valid: true}})
	if err != nil {
		t.Fatal(err)
	}
	f.run = run
	return f
}

func (f agreedFixture) list(t *testing.T, path string, fill byte, status string) {
	t.Helper()
	if err := f.Upsert(t.Context(), FileRow{
		VolumeID: f.peer.VolumeID, Path: path, Blake3: digest(fill), SizeBytes: 1, MtimeNs: 1,
		Status: status, FirstSeenRunID: f.run, LastSeenRunID: f.run, IndexedAtNs: 1,
	}, nil); err != nil {
		t.Fatal(err)
	}
}

func (f agreedFixture) requireAgreed(t *testing.T, peer Peer, path string, fill byte) {
	t.Helper()
	want := digest(fill)
	if fill == 0 {
		want = nil
	}
	if got, err := f.GetAgreed(t.Context(), peer, path); err != nil || !bytes.Equal(got.Blake3, want) || got.Deleted {
		t.Errorf("agreed on %s = %+v, %v, want %x", path, got, err, want)
	}
}

func (f agreedFixture) requireAgreedDeleted(t *testing.T, peer Peer, path string, fill byte) {
	t.Helper()
	if got, err := f.GetAgreed(t.Context(), peer, path); err != nil || !bytes.Equal(got.Blake3, digest(fill)) || !got.Deleted {
		t.Errorf("agreed on %s = %+v, %v, want %x as deleted", path, got, err, digest(fill))
	}
}

func TestAgreeKeepsTheLastVersionPerPeer(t *testing.T) {
	f := newAgreedFixture(t)
	f.requireAgreed(t, f.peer, "a", 0)
	for _, fill := range []byte{1, 2, 2} {
		if err := f.Agree(t.Context(), f.peer, []AgreedFile{{"a", digest(fill)}, {"b", digest(3)}}); err != nil {
			t.Fatal(err)
		}
	}
	f.requireAgreed(t, f.peer, "a", 2)
	f.requireAgreed(t, f.peer, "b", 3)
	f.requireAgreed(t, f.other, "a", 0)
	if err := f.Agree(t.Context(), f.other, []AgreedFile{{"a", digest(4)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.ForgetAgreed(t.Context(), f.peer); err != nil {
		t.Fatal(err)
	}
	f.requireAgreed(t, f.peer, "a", 0)
	f.requireAgreed(t, f.other, "a", 4)
}

func TestUnagreedFilesOfAnUnchangedFolder(t *testing.T) {
	f := newAgreedFixture(t)
	f.list(t, "trips/a", 1, StatusPresent)
	f.list(t, "trips/2026/b", 2, StatusPresent)
	f.list(t, "trips/gone", 3, StatusMissing)
	f.list(t, "trips/known", 5, StatusPresent)
	f.list(t, "trips/back", 6, StatusPresent)
	f.list(t, "trips-old/c", 4, StatusPresent)
	if err := f.Agree(t.Context(), f.peer, []AgreedFile{{"trips/a", digest(9)}, {"trips/known", digest(5)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.AgreeDeleted(t.Context(), f.peer, []AgreedFile{{"trips/back", digest(6)}}); err != nil {
		t.Fatal(err)
	}
	folder, err := f.GetFolderByPath(t.Context(), f.peer.VolumeID, "trips")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		deep []byte
		want []string
	}{{digest(8), nil}, {folder.DeepBlake3, []string{"trips/2026/b", "trips/a", "trips/back"}}} {
		files, err := f.ListUnagreedBelow(t.Context(), f.peer, "trips", c.deep)
		if got := pathsOf(files); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("not agreed below trips = %v, %v, want %v", got, err, c.want)
		}
	}
}

func pathsOf(files []AgreedFile) []string {
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	return paths
}

func TestRecordFetchedKeepsTheOldVersionAsHistory(t *testing.T) {
	f := newAgreedFixture(t)
	f.list(t, "trips/a", 1, StatusPresent)
	if err := f.RecordFetched(t.Context(), f.run, f.peer, AgreedFile{"trips/a", digest(2)}); err != nil {
		t.Fatal(err)
	}
	f.requireSuperseded(t, "trips/a")
	f.requireAgreed(t, f.peer, "trips/a", 2)

	if err := f.RecordFetched(t.Context(), f.run, f.peer, AgreedFile{"new/b", digest(3)}); err != nil {
		t.Fatal(err)
	}
	f.requireAgreed(t, f.peer, "new/b", 3)
	if _, err := f.GetFolderByPath(t.Context(), f.peer.VolumeID, "new"); !IsNotFound(err) {
		t.Errorf("folder of an unlisted file: %v, want no row", err)
	}
}

func TestRecordRenamedMovesTheAgreement(t *testing.T) {
	f := newAgreedFixture(t)
	f.list(t, "plan.txt", 1, StatusPresent)
	if err := f.Agree(t.Context(), f.peer, []AgreedFile{{"plan.txt", digest(9)}}); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordRenamed(t.Context(), f.run, f.peer, "plan.txt", AgreedFile{"plan (edited).txt", digest(1)}); err != nil {
		t.Fatal(err)
	}
	f.requireSuperseded(t, "plan.txt")
	f.requireAgreed(t, f.peer, "plan.txt", 0)
	f.requireAgreed(t, f.peer, "plan (edited).txt", 1)
}

func (f agreedFixture) requireSuperseded(t *testing.T, path string) {
	t.Helper()
	rows, err := f.ListHistoryByPath(t.Context(), f.peer.VolumeID, path)
	if err != nil || len(rows) != 1 || rows[0].Status != StatusSuperseded {
		t.Errorf("rows of %s = %+v, %v, want one superseded", path, rows, err)
	}
}

func TestSyncsWithAPeerAreToldApartByWhoPushed(t *testing.T) {
	ctx := context.Background()
	f := newAgreedFixture(t)
	if id, err := f.LatestPeerRun(ctx, f.peer); err != nil || id != 0 {
		t.Errorf("before a session = %d, %v", id, err)
	}
	if known, err := f.PushedAs(ctx, f.peer, f.run, 70); err != nil || !known {
		t.Errorf("a run without an answer: %v, %v, want known", known, err)
	}
	if err := f.SetCorrelatedRunID(ctx, f.run, 70); err != nil {
		t.Fatal(err)
	}
	if id, err := f.LatestPeerRun(ctx, f.peer); err != nil || id != 70 {
		t.Errorf("the peer's run = %d, %v, want 70", id, err)
	}
	if known, err := f.PushedAs(ctx, f.peer, f.run, 70); err != nil || !known {
		t.Errorf("own run: %v, %v, want known", known, err)
	}
	if known, err := f.PushedAs(ctx, f.peer, f.run, 71); err != nil || known {
		t.Errorf("a run the peer counts under another number: %v, %v", known, err)
	}
	if known, err := f.PushedAs(ctx, f.other, f.run, 70); err != nil || known {
		t.Errorf("a run to another machine counts: %v, %v", known, err)
	}
	if receives, err := f.ReceivesSyncs(ctx, f.peer.VolumeID); err != nil || receives {
		t.Errorf("only pushed: receives = %v, %v", receives, err)
	}
	inbound, err := f.BeginPeerSyncRun(ctx, f.peer.VolumeID, f.other.NodeID, 5, "vault")
	if err != nil {
		t.Fatal(err)
	}
	if receives, err := f.ReceivesSyncs(ctx, f.peer.VolumeID); err != nil || !receives {
		t.Errorf("a sync came in: receives = %v, %v", receives, err)
	}
	if own, theirs, err := f.LatestReceivedRun(ctx, f.other); err != nil || own != inbound || theirs != 5 {
		t.Errorf("last received = %d as %d, %v, want %d as 5", own, theirs, err, inbound)
	}
	if own, theirs, err := f.LatestReceivedRun(ctx, f.peer); err != nil || own != 0 || theirs != 0 {
		t.Errorf("last received from the hub = %d as %d, %v, want none", own, theirs, err)
	}
	if id, err := f.LatestPeerRun(ctx, f.other); err != nil || id != 0 {
		t.Errorf("own session with vault = %d, %v, want none", id, err)
	}
}
