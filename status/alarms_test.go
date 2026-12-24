package status

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// TestBuildUntargetedAlarms: an alarm gets a node-wide line when no volume
// names its destination and `verify` runs on it.
func TestBuildUntargetedAlarms(t *testing.T) {
	cases := map[string]struct {
		syncTo, required []string
		destination      *config.Destination
		want             int
	}{
		"no volume names it":     {destination: &config.Destination{Name: "dest", Type: "local"}, want: 1},
		"a volume syncs to it":   {syncTo: []string{"dest"}, destination: &config.Destination{Name: "dest", Type: "local"}},
		"a volume requires it":   {required: []string{"dest"}, destination: &config.Destination{Name: "dest", Type: "local"}},
		"not in the config":      {},
		"a destination is kopia": {destination: &config.Destination{Name: "dest", Type: "kopia"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := setupStore(t)
			ctx := context.Background()
			root, idx := indexTree(t, s, "docs")
			if _, err := s.RaiseDestinationAlarm(ctx, "dest", store.AlarmKindVerifyMismatch, "missing=1", idx.RunID); err != nil {
				t.Fatalf("RaiseDestinationAlarm: %v", err)
			}
			cfg := cfgFor("docs", root, tc.syncTo, tc.required, nil, nil)
			delete(cfg.Destinations, "dest")
			if tc.destination != nil {
				cfg.Destinations["dest"] = tc.destination
			}
			rep, err := Build(ctx, s, cfg)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if len(rep.UntargetedAlarms) != tc.want {
				t.Fatalf("untargeted alarms = %+v, want %d", rep.UntargetedAlarms, tc.want)
			}
			if got := rep.NodeLevel() == LevelCritical; got != (tc.want > 0) {
				t.Errorf("node level = %v", rep.NodeLevel())
			}
		})
	}
}
