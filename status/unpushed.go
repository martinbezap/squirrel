package status

import (
	"context"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// NeverPushedLabel is the line under the grid for a required target that this
// node neither syncs to nor has pushed to, and "" for any other target.
func NeverPushedLabel(t TargetStatus) string {
	if !t.Required || t.SyncTarget || t.LastSyncAgo != nil {
		return ""
	}
	summary, advice := offload.NeverPushed(t.Name)
	return summary + ": " + advice
}

// canNeverFree reports whether a required target is one that no push of this
// node reaches: it is left out of sync_to and has no successful push on record.
func canNeverFree(ctx context.Context, s *store.Store, volID int64, vol *config.Volume, name string, kind TargetKind) (bool, error) {
	if !contains(vol.OffloadRequires, name) || contains(vol.SyncTo, name) {
		return false, nil
	}
	pushed, err := s.LastSuccessfulWholeVolumePushRunID(ctx, volID, name, store.PushKindFor(kind == KindDestination))
	return pushed == 0, err
}

// neverPushedDurability is the durability of such a target. LocalContent is
// set whatever the volume holds, so that DURABLE reads no.
func neverPushedDurability() *Durability {
	return &Durability{LocalContent: true, Level: LevelWarn}
}
