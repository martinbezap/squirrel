package status

import (
	"context"
	"database/sql"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// receivePush records a push of the volume that the node named from made to
// this one, as the receiving agent does.
func receivePush(t *testing.T, s *store.Store, volID int64, from string) {
	t.Helper()
	ctx := context.Background()
	peer, err := s.GetOrCreateOriginNode(ctx, from)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.BeginPeerSyncRun(ctx, volID, peer.ID, 1, from)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, id, store.RunStatusSuccess, "", 3); err != nil {
		t.Fatal(err)
	}
}

func nasTarget(t *testing.T, s *store.Store, root string) TargetStatus {
	t.Helper()
	cfg := cfgFor("photos", root, []string{"nas"}, nil, nil, []string{"nas"})
	rep, err := Build(context.Background(), s, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return rep.Volumes[0].Targets[0]
}

// TestInboundPushIsNoSyncOfThisNode: a push that nas made to this node leaves
// the target nas waiting for this node's first sync.
func TestInboundPushIsNoSyncOfThisNode(t *testing.T) {
	s := setupStore(t)
	root, _ := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(context.Background(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	receivePush(t, s, v.ID, "nas")

	target := nasTarget(t, s, root)
	if target.LastSyncAgo != nil || target.SyncLevel != LevelWarn {
		t.Errorf("target = last sync %v, level %s, want no sync and amber", target.LastSyncAgo, target.SyncLevel)
	}
}

// TestInboundPushKeepsOwnFailureVisible: the target stays red for this node's
// failed sync after a push that nas made to this node.
func TestInboundPushKeepsOwnFailureVisible(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, _ := indexTree(t, s, "photos")
	v, err := s.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	nas, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := s.BeginSyncRunIfClear(ctx, store.SyncRunSpec{VolumeID: v.ID, Destination: "nas", PeerNodeID: sql.NullInt64{Int64: nas.ID, Valid: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, id, store.RunStatusFailed, "disk full", 0); err != nil {
		t.Fatal(err)
	}
	receivePush(t, s, v.ID, "nas")

	target := nasTarget(t, s, root)
	if target.LastOutcome != store.RunStatusFailed || target.SyncLevel != LevelCritical {
		t.Errorf("target = last outcome %q, level %s, want failed and red", target.LastOutcome, target.SyncLevel)
	}
}
