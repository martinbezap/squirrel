package status

import (
	"context"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// VerifyFailure is what stands against a destination or machine that holds
// content of a volume until `verify` succeeds over it.
type VerifyFailure struct {
	// Destination names the destination or, when Machine is set, the machine.
	Destination string
	Ago         time.Duration
	Reason      string
	// FoundLoss is set when the pass counted something missing or changed,
	// and Mirror when the destination's layout is a mirror.
	FoundLoss, Mirror, Machine bool
	// Recovered is set when all that stands against the destination is that the
	// index was installed from a snapshot.
	Recovered bool
	// Overdue is set when the destination holds freed files of the volume, or
	// files of it were freed on the machine's word, and
	// no check succeeded within verify_warn_after. Ago is then the age
	// of the last one, unless NeverChecked.
	Overdue, NeverChecked bool
}

// verifyJudge holds what every volume's destinations and machines are judged
// against.
type verifyJudge struct {
	store   *store.Store
	cfg     *config.Config
	history store.VerifyHistory
	alarms  map[string]store.DestinationAlarm
	now     time.Time
}

// apply lists on the volume what stands against each destination and machine
// among its targets and fleet places, raises such a target to at least amber, and dates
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
	return j.dateFleet(ctx, vs.Fleet, vs.volumeID)
}

// against returns what stands against the destination or machine for the
// volume: a machine's alarm, which names the lost file, a standing failure, or
// else a check overdue. It takes the names this config can run `verify` on, so
// the command the surfaces name always works.
func (j verifyJudge) against(ctx context.Context, name string, volumeID int64) (VerifyFailure, bool, error) {
	destination, machine := j.cfg.Destinations[name], j.cfg.Nodes[name] != nil
	if !machine && (destination == nil || !destination.Verifiable()) {
		return VerifyFailure{}, false, nil
	}
	line := VerifyFailure{Destination: name, Machine: machine, Mirror: destination != nil && destination.Layout == config.LayoutMirror}
	if alarm, ok := j.alarms[name]; ok && machine {
		line.Ago, line.Reason, line.FoundLoss = j.now.Sub(time.Unix(0, alarm.RaisedAtNs)), alarm.Detail, true
		return line, true, nil
	}
	failure, failed := j.history.Standing[name]
	if !failed {
		overdue, err := j.overdue(ctx, &line, volumeID)
		return line, overdue, err
	}
	line.Ago = j.now.Sub(time.Unix(0, failure.RecordedAtNs))
	line.Reason, line.FoundLoss, line.Recovered = failure.Reason, failure.FoundLoss, failure.Recovered
	return line, true, nil
}

// overdue reports whether a freed file of the volume has relied on the
// destination or machine for verify_warn_after without a successful check, and
// fills line accordingly.
func (j verifyJudge) overdue(ctx context.Context, line *VerifyFailure, volumeID int64) (bool, error) {
	checked, ever := j.history.Checked[line.Destination]
	limit := j.cfg.VerifyWarnAfter(line.Destination)
	if j.within(limit, checked) {
		return false, nil
	}
	relied, err := j.reliedOnBeyond(ctx, line, volumeID, limit)
	if err != nil || !relied {
		return false, err
	}
	line.Overdue, line.NeverChecked = true, !ever
	if ever {
		line.Ago = *ageSince(checked, j.now)
	}
	return true, nil
}

// reliedOnBeyond reports whether a freed file of the volume relies on line's
// destination or machine, since more than limit ago: since the volume's first
// sync to a destination that holds one, or since the first offload that freed
// one on a machine's word. The search for a freed file comes last: it alone
// grows with the volume.
func (j verifyJudge) reliedOnBeyond(ctx context.Context, line *VerifyFailure, volumeID int64, limit time.Duration) (bool, error) {
	if line.Machine {
		freed, err := j.store.FreedOnWordSince(ctx, volumeID, line.Destination)
		if store.IsNotFound(err) {
			return false, nil
		}
		return err == nil && !j.within(limit, freed), err
	}
	synced, err := j.store.FirstSyncEndedAfter(ctx, volumeID, line.Destination, j.history.Reset[line.Destination])
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil || j.within(limit, synced) {
		return false, err
	}
	return j.store.DestinationHoldsFreedFile(ctx, volumeID, line.Destination)
}

// within reports whether atNs is at most limit away from now. A clock that was
// ahead leaves times in the future, and one far off says nothing about when the
// check or sync ran.
func (j verifyJudge) within(limit time.Duration, atNs int64) bool {
	return j.now.Sub(time.Unix(0, atNs)).Abs() <= limit
}

// dateFleet sets LAST VERIFIED of the fleet places. A destination `verify` runs
// on reads its last successful check, and so does a machine on whose word files
// of the volume were freed. Any other machine and a relayed destination read
// none, since the time recorded there is that of a push. A kopia repository
// checks itself on every push and keeps that time.
func (j verifyJudge) dateFleet(ctx context.Context, places []FleetPlace, volumeID int64) error {
	for i := range places {
		p := &places[i]
		if p.Kind == KindDestination && !j.cfg.Destinations[p.Name].Verifiable() {
			continue
		}
		p.LastVerifiedAgo = nil
		if p.Kind == KindNode {
			_, err := j.store.FreedOnWordSince(ctx, volumeID, p.Name)
			if store.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
		} else if p.Kind != KindDestination {
			continue
		}
		at, checked := j.history.Checked[p.Name]
		if checked {
			p.LastVerifiedAgo = ageSince(at, j.now)
		}
		p.NeverVerified = !checked
	}
	return nil
}
