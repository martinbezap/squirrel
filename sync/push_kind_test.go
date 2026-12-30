package sync

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// seedPeerSync records a successful push of the volume to a peer of the
// destination's name, as an earlier config would have.
func (f *mirrorFixture) seedPeerSync(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	peer, err := f.store.GetOrCreateOriginNode(ctx, f.pair.Destination.Name)
	if err != nil {
		t.Fatal(err)
	}
	id, blocker, err := f.store.BeginSyncRunIfClear(ctx, store.SyncRunSpec{
		VolumeID: f.volumeID(t), Destination: f.pair.Destination.Name,
		PeerNodeID: sql.NullInt64{Int64: peer.ID, Valid: true},
	})
	if err != nil || blocker != nil {
		t.Fatalf("BeginSyncRunIfClear: blocker=%v err=%v", blocker, err)
	}
	if err := f.store.FinishRun(ctx, id, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyAfterABrokenFirstPushOfAFormerPeerFreesNothing: a name that was a
// peer and is a destination now has no sync to the destination until one
// succeeds, so a verify pass after a broken-off first push records no proof.
func TestVerifyAfterABrokenFirstPushOfAFormerPeerFreesNothing(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.seedPeerSync(t)

	rep, err := f.pushCrashing(t, func(c transportCall) bool {
		return c.op == "put" && strings.Contains(c.name, IndexDirName)
	}, crashBefore)
	if !crashedOn(rep, err) {
		t.Fatalf("push: status=%q err=%v, want the crash at the receipt", rep.Status, err)
	}
	if verified, err := VerifyRemote(context.Background(), f.store, f.pair.Destination); err != nil || !verified.Clean() {
		t.Fatalf("verify = %+v, %v", verified, err)
	}

	freed, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"a.txt"}, Require: []string{"usb"}, RequireDests: declared(f.pair.Destination), Looks: takenAsRecorded(declared(f.pair.Destination)),
	})
	if err != nil {
		t.Fatalf("offload: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.src, "a.txt")); err != nil {
		t.Fatalf("offload freed a file of a push that broke off: %+v", freed.Results)
	}
}
