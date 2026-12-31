package store

import (
	"context"
	"testing"
)

// TestGiveUpRestoreInAFolderOthersSyncTo: the given-up file counts as lost and
// stays one to restore, no agreement about it is left, and a freed file stays
// freed.
func TestGiveUpRestoreInAFolderOthersSyncTo(t *testing.T) {
	ctx := context.Background()
	f := newAgreedFixture(t)
	volume := f.peer.VolumeID
	for path, fill := range map[string]byte{"lost.jpg": 1, "freed.jpg": 2} {
		row := FileRow{VolumeID: volume, Path: path, Blake3: digest(fill), SizeBytes: 1,
			Status: StatusPresent, FirstSeenRunID: f.run, LastSeenRunID: f.run}
		if err := f.Upsert(ctx, row, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.Agree(ctx, f.peer, []AgreedFile{{path, digest(fill)}}); err != nil {
			t.Fatal(err)
		}
	}
	freed, err := f.GetByPath(ctx, volume, "freed.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.MarkOffloaded(ctx, volume, "freed.jpg", freed.ContentID, f.run); err != nil {
		t.Fatal(err)
	}
	if _, err := f.BeginPeerSyncRun(ctx, volume, f.other.NodeID, 5, "vault"); err != nil {
		t.Fatal(err)
	}
	restore, err := f.BeginRestoreRun(ctx, volume, "backup", false)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.GiveUpRestore(ctx, volume, restore, []string{"lost.jpg", "freed.jpg", "never.jpg"}); err != nil {
		t.Fatal(err)
	}

	lost, err := f.GetByPath(ctx, volume, "lost.jpg")
	if err != nil || lost.Status != StatusMissing {
		t.Fatalf("lost.jpg = %+v, %v; want missing", lost, err)
	}
	if wanted, err := f.GivenUpByRestore(ctx, lost); err != nil || !wanted {
		t.Errorf("GivenUpByRestore(lost.jpg) = %v, %v", wanted, err)
	}
	if rows, err := f.ListRestorableContent(ctx, volume); err != nil || len(rows) != 2 {
		t.Errorf("to restore = %+v, %v; want both files", rows, err)
	}
	f.requireAgreed(t, f.peer, "lost.jpg", 0)
	f.requireAgreed(t, f.peer, "freed.jpg", 2)
	if row, err := f.GetByPath(ctx, volume, "freed.jpg"); err != nil || row.Status != StatusOffloaded {
		t.Errorf("freed.jpg = %+v, %v; want offloaded", row, err)
	}
	self, err := f.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a, err := f.GetDestinationAlarm(ctx, self.Name); err != nil || a.Kind != AlarmKindFilesLost {
		t.Errorf("alarm = %+v, %v; want files-lost", a, err)
	}
}
