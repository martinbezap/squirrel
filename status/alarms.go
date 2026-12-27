package status

import (
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// untargetedAlarms keeps the alarms of cfg's destinations and machines that no
// volume names in sync_to or offload_requires. It takes the names this config can
// run `verify` on, so the command the line names works.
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
		d := cfg.Destinations[a.Destination]
		if (d != nil && d.Verifiable() || cfg.Nodes[a.Destination] != nil) && !targeted(a.Destination) {
			out = append(out, a)
		}
	}
	return out
}
