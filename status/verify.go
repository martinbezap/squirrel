package status

import (
	"context"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// VerifyFailure is what stands against a destination that holds content of a
// volume until `verify` succeeds over it.
type VerifyFailure struct {
	Destination string
	Ago         time.Duration
	Reason      string
	// FoundLoss is set when the pass counted something missing or changed,
	// and Mirror when the destination's layout is a mirror.
	FoundLoss, Mirror bool
	// Recovered is set when all that stands against the destination is that the
	// index was installed from a snapshot.
	Recovered bool
	// Overdue is set when the destination holds freed files of the volume and
	// no check succeeded within verify_warn_after. Ago is then the age
	// of the last one, unless NeverChecked.
	Overdue, NeverChecked bool
}

// verifyJudge holds what every volume's destinations are judged against.
type verifyJudge struct {
	store   *store.Store
	cfg     *config.Config
	history store.VerifyHistory
	now     time.Time
}

// apply lists on the volume what stands against each destination among its
// targets and fleet places, raises such a target to at least amber, and dates
// the last check of the fleet places.
func (j verifyJudge) apply(ctx context.Context, vs *VolumeStatus) error {
	for i := range vs.Targets {
		t := &vs.Targets[i]
		failure, found, err := j.against(ctx, t.Name, vs.volumeID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		vs.VerifyFailures = append(vs.VerifyFailures, failure)
		t.Unverified = failure.Recovered || failure.Overdue
		t.VerifyFailed = !t.Unverified
		t.SyncLevel = worst(t.SyncLevel, LevelWarn)
	}
	for _, p := range vs.Fleet {
		if p.SyncTarget || p.Required {
			continue
		}
		failure, found, err := j.against(ctx, p.Name, vs.volumeID)
		if err != nil {
			return err
		}
		if found {
			vs.VerifyFailures = append(vs.VerifyFailures, failure)
		}
	}
	j.dateFleet(vs.Fleet)
	return nil
}

// against returns what stands against the destination for the volume: a
// standing failure, or else a check overdue. It takes the destinations this
// config can run `verify` on, so the command the surfaces name always works.
func (j verifyJudge) against(ctx context.Context, name string, volumeID int64) (VerifyFailure, bool, error) {
	destination := j.cfg.Destinations[name]
	if destination == nil || !destination.Verifiable() {
		return VerifyFailure{}, false, nil
	}
	line := VerifyFailure{Destination: name, Mirror: destination.Layout == config.LayoutMirror}
	failure, failed := j.history.Standing[name]
	if !failed {
		overdue, err := j.overdue(ctx, &line, volumeID)
		return line, overdue, err
	}
	line.Ago = j.now.Sub(time.Unix(0, failure.RecordedAtNs))
	line.Reason, line.FoundLoss, line.Recovered = failure.Reason, failure.FoundLoss, failure.Recovered
	return line, true, nil
}

// overdue reports whether the destination holds a freed file of the volume and
// verify_warn_after has passed since the last successful check, or since the
// volume's first sync there where that is later, and fills line accordingly.
// The search for a freed file comes last: it alone grows with the volume.
func (j verifyJudge) overdue(ctx context.Context, line *VerifyFailure, volumeID int64) (bool, error) {
	synced, err := j.store.FirstSyncEndedAfter(ctx, volumeID, line.Destination, j.history.Reset[line.Destination])
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	checked, ever := j.history.Checked[line.Destination]
	limit := j.cfg.VerifyWarnAfter(line.Destination)
	if j.within(limit, synced) || j.within(limit, checked) {
		return false, nil
	}
	holds, err := j.store.DestinationHoldsFreedFile(ctx, volumeID, line.Destination)
	if err != nil || !holds {
		return false, err
	}
	line.Overdue, line.NeverChecked = true, !ever
	if ever {
		line.Ago = *ageSince(checked, j.now)
	}
	return true, nil
}

// within reports whether atNs is at most limit away from now. A clock that was
// ahead leaves times in the future, and one far off says nothing about when the
// check or sync ran.
func (j verifyJudge) within(limit time.Duration, atNs int64) bool {
	return j.now.Sub(time.Unix(0, atNs)).Abs() <= limit
}

// dateFleet sets LAST VERIFIED of the fleet places. A destination `verify` runs
// on reads its last successful check. A machine and a relayed
// destination read none, since the time recorded there is that of a push. A
// kopia repository checks itself on every push and keeps that time.
func (j verifyJudge) dateFleet(places []FleetPlace) {
	for i := range places {
		p := &places[i]
		if p.Kind != KindDestination {
			p.LastVerifiedAgo = nil
			continue
		}
		if !j.cfg.Destinations[p.Name].Verifiable() {
			continue
		}
		p.LastVerifiedAgo = nil
		at, checked := j.history.Checked[p.Name]
		if checked {
			p.LastVerifiedAgo = ageSince(at, j.now)
		}
		p.NeverVerified = !checked
	}
}
