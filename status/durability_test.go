package status

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// TestBuildKopiaComponent: a kopia-verify component leaves an offload-required
// target uncovered and amber, matching the gate that refuses it, and leaves a
// target that is only synced to covered.
func TestBuildKopiaComponent(t *testing.T) {
	cases := map[string]struct {
		syncTo, requires []string
		covered          bool
		level            Level
	}{
		"required":  {requires: []string{"repo"}, covered: false, level: LevelWarn},
		"sync only": {syncTo: []string{"repo"}, covered: true, level: LevelOK},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := setupStore(t)
			ctx := context.Background()
			root, idx := indexTree(t, s, "photos")
			v, err := s.GetVolumeByName(ctx, "photos")
			if err != nil {
				t.Fatalf("GetVolumeByName: %v", err)
			}
			self, err := s.GetSelfNode(ctx)
			if err != nil {
				t.Fatalf("GetSelfNode: %v", err)
			}
			if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "repo", self.ID, idx.RunID, store.VerifyMethodKopia, false); err != nil {
				t.Fatalf("seed vector: %v", err)
			}
			recordSuccessfulSync(t, s, v.ID, "repo")

			rep, err := Build(ctx, s, cfgFor("photos", root, c.syncTo, c.requires, []string{"repo"}, nil))
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			vs := rep.Volumes[0]
			dur := vs.Targets[0].Durability
			if dur == nil || (dur.Durable == DurableYes) != c.covered || dur.Method != store.VerifyMethodKopia {
				t.Fatalf("durability = %+v, want covered %v with the kopia method", dur, c.covered)
			}
			if vs.Level() != c.level {
				t.Errorf("volume level = %v, want %v", vs.Level(), c.level)
			}
		})
	}
}
