package status

import (
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// VerifyFailure is the standing failure of `verify` over a destination that
// holds content of a volume.
type VerifyFailure struct {
	Destination string
	Ago         time.Duration
	Reason      string
	// FoundLoss is set when the pass counted something missing or changed,
	// and Mirror when the destination's layout is a mirror.
	FoundLoss, Mirror bool
}

// applyVerifyFailures lists on the volume each standing verify failure of a
// destination among its targets and fleet places, and raises a failed target
// to at least amber. It takes the destinations this config can run `verify`
// on, so the command the surfaces name always works.
func applyVerifyFailures(vs *VolumeStatus, cfg *config.Config, failures map[string]store.VerifyFailure, now time.Time) {
	add := func(name string) bool {
		failure, failed := failures[name]
		destination := cfg.Destinations[name]
		if !failed || destination == nil || !destination.Verifiable() {
			return false
		}
		vs.VerifyFailures = append(vs.VerifyFailures, VerifyFailure{
			Destination: name,
			Ago:         now.Sub(time.Unix(0, failure.RecordedAtNs)),
			Reason:      failure.Reason,
			FoundLoss:   failure.FoundLoss,
			Mirror:      destination.Layout == config.LayoutMirror,
		})
		return true
	}
	for i := range vs.Targets {
		if t := &vs.Targets[i]; add(t.Name) {
			t.VerifyFailed = true
			t.SyncLevel = worst(t.SyncLevel, LevelWarn)
		}
	}
	for _, p := range vs.Fleet {
		if !p.SyncTarget && !p.Required {
			add(p.Name)
		}
	}
}
