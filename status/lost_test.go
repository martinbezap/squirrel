package status

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// pack records a new pack of the file on destination and returns its id.
func (p presence) pack(destination, name string, key byte) int64 {
	p.t.Helper()
	ctx := context.Background()
	row := p.row(name)
	pack := store.Pack{PackKey: make([]byte, 32), CreatedRunID: row.FirstSeenRunID}
	pack.PackKey[0] = key
	if err := p.s.RecordPack(ctx, store.PackWrite{Pack: pack, Members: []store.PackMember{{ContentID: row.ContentID}}},
		store.RemotePack{Destination: destination, UploadedRunID: row.FirstSeenRunID}); err != nil {
		p.t.Fatalf("RecordPack: %v", err)
	}
	member, err := p.s.GetPackMember(ctx, row.ContentID, destination)
	if err != nil {
		p.t.Fatalf("GetPackMember: %v", err)
	}
	return member.PackID
}

// copyTo records a live mirror copy of the file on destination and returns its id.
func (p presence) copyTo(destination, name string) int64 {
	p.t.Helper()
	ctx := context.Background()
	row := p.row(name)
	folder, err := p.s.GetOrCreateFolder(ctx, p.vol.ID, "")
	if err != nil {
		p.t.Fatalf("GetOrCreateFolder: %v", err)
	}
	id, err := p.s.BeginRemotePathCommit(ctx, store.RemotePathWrite{
		Destination: destination, FolderID: folder, Name: name, ContentID: row.ContentID, RunID: row.FirstSeenRunID,
	})
	if err != nil {
		p.t.Fatalf("BeginRemotePathCommit: %v", err)
	}
	if err := p.s.ConfirmRemotePathsLive(ctx, id); err != nil {
		p.t.Fatalf("ConfirmRemotePathsLive: %v", err)
	}
	return id
}

func TestMissingCountsAFileWhoseEveryCopyThereIsLost(t *testing.T) {
	ctx := context.Background()
	p := newPresence(t, "packed", "mirror")
	p.push("packed", "mirror")
	p.record("packed", "a.txt")
	pack := p.pack("packed", "b.txt", 1)
	copied := p.copyTo("mirror", "c.txt")
	p.wantPlaces(FleetSame, 0, DurableYes, "packed", "mirror")

	run := p.row("a.txt").FirstSeenRunID
	alarm := store.DestinationAlarm{Destination: "packed", Kind: store.AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: run}
	if _, err := p.s.LoseUpload(ctx, store.ObjectUpload, p.row("a.txt").ContentID, alarm, false); err != nil {
		t.Fatalf("LoseUpload: %v", err)
	}
	if _, err := p.s.LoseUpload(ctx, store.PackUpload, pack, alarm, false); err != nil {
		t.Fatalf("LoseUpload: %v", err)
	}
	alarm.Destination = "mirror"
	if _, _, err := p.s.LoseStoredRemotePath(ctx, copied, store.RemotePathLive, alarm); err != nil {
		t.Fatalf("LoseStoredRemotePath: %v", err)
	}
	p.wantPlaces(FleetBehind, 2, DurableNo, "packed")
	p.wantPlaces(FleetBehind, 1, DurableNo, "mirror")

	p.pack("packed", "a.txt", 2)
	p.wantPlaces(FleetBehind, 1, DurableNo, "packed")
	p.copyTo("mirror", "c.txt")
	p.wantPlaces(FleetSame, 0, DurableYes, "mirror")
}
