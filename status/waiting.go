package status

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/store"
)

// WaitingDeletions counts the files that are gone from this machine and that no
// other one deletes until a person confirms it. Why says what makes them wait.
type WaitingDeletions struct {
	Files int
	Why   string
}

// waitingDeletions looks for them at every machine which the volume syncs to.
func waitingDeletions(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, volID int64) (map[string]WaitingDeletions, error) {
	waiting := map[string]WaitingDeletions{}
	modes, err := s.PeerModes(ctx, volID)
	if err != nil {
		return nil, err
	}
	for _, name := range vol.SyncTo {
		if cfg.Nodes[name] == nil {
			continue
		}
		node, err := s.GetNodeByName(ctx, name)
		if store.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("look up machine %q: %w", name, err)
		}
		mode, heard := modes[name]
		if !heard {
			mode = vol.Mode
		}
		found, err := deletions.Find(ctx, s, vol.Path, store.Peer{NodeID: node.ID, VolumeID: volID}, mode, false)
		if err != nil {
			return nil, fmt.Errorf("look for deletions that wait: %w", err)
		}
		if n := len(found.Waiting); n > 0 {
			waiting[name] = WaitingDeletions{Files: n, Why: found.Why}
		}
	}
	return waiting, nil
}

// WaitingLabels has one line for each different set of deletions that wait.
func WaitingLabels(v VolumeStatus) []string {
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(v.Waiting)) {
		w := v.Waiting[name]
		if line := deletions.Sentence(v.Name, w.Files, w.Why); !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return lines
}
