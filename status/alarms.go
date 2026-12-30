package status

import (
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// untargetedAlarms keeps the alarm about lost files, and the alarms of cfg's
// destinations and machines that no volume names in sync_to or offload_requires.
// Of the latter it takes the names this config can run `verify` on, so the
// command the line names works.
func untargetedAlarms(cfg *config.Config, alarms []store.DestinationAlarm) []store.DestinationAlarm {
	targeted := func(name string) bool {
		for _, vol := range cfg.Volumes {
			if slices.Contains(orderedTargets(vol), name) {
				return true
			}
		}
		return false
	}
	var out []store.DestinationAlarm
	for _, a := range alarms {
		configured := cfg.Destinations[a.Destination] != nil || cfg.Nodes[a.Destination] != nil
		if a.Kind == store.AlarmKindFilesLost || configured && !targeted(a.Destination) {
			out = append(out, a)
		}
	}
	return out
}
