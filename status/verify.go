package status

import (
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// VerifyFailure is the last `verify` of a destination that did not end in
// success, standing until a pass reads everything.
type VerifyFailure struct {
	Ago    time.Duration
	Reason string
}

// applyVerifyFailures raises each target whose destination has a standing
// verify failure to at least amber. It takes the destinations this config can
// run `verify` on, so the command the surfaces name always works.
func applyVerifyFailures(vs *VolumeStatus, cfg *config.Config, failures map[string]store.VerifyFailure, now time.Time) {
	for i := range vs.Targets {
		t := &vs.Targets[i]
		failure, failed := failures[t.Name]
		destination := cfg.Destinations[t.Name]
		if !failed || destination == nil || !destination.Verifiable() {
			continue
		}
		t.VerifyFailure = &VerifyFailure{Ago: now.Sub(time.Unix(0, failure.RecordedAtNs)), Reason: failure.Reason}
		t.SyncLevel = worst(t.SyncLevel, LevelWarn)
	}
}
