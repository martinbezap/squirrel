package agent

import (
	"context"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// TestInboundPushLeavesOwnSyncDue: a push that nas made to this node leaves
// this node's own scheduled push to nas due.
func TestInboundPushLeavesOwnSyncDue(t *testing.T) {
	vol := &config.Volume{Name: "photos", SyncTo: []string{"nas"}, SyncEvery: time.Hour}
	f := newSchedulerFixture(t, vol)
	ctx := context.Background()
	v, err := f.store.CreateVolume(ctx, vol.Name, vol.Path)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := f.store.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.store.BeginPeerSyncRun(ctx, v.ID, peer.ID, 1, "nas")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, id, store.RunStatusSuccess, "", 3); err != nil {
		t.Fatal(err)
	}

	due, err := f.scheduler().syncDue(ctx, v.ID, "nas", vol.SyncEvery)
	if err != nil {
		t.Fatal(err)
	}
	if !due {
		t.Error("own sync to nas is not due after a push that nas made here")
	}
}
