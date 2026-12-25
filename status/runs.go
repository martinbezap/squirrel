package status

import (
	"context"
	"database/sql"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// latestSuccessfulSync returns the most recent fully-landed sync to the
// target, or nil when there is none.
func latestSuccessfulSync(ctx context.Context, s *store.Store, volID int64, name string, kind TargetKind) (*store.Run, error) {
	return newestPush(kind, func(to store.PushKind) (store.Run, error) {
		return s.LatestSuccessfulSyncRun(ctx, volID, name, to)
	})
}

// latestTerminalSync returns the target's most recent terminal sync run of
// any outcome (success, partial, failed, refused), or nil when there is
// none. It is the basis for the standing-state classification: a refused
// or failed latest run outranks an older success.
func latestTerminalSync(ctx context.Context, s *store.Store, volID int64, name string, kind TargetKind) (*store.Run, error) {
	return newestPush(kind, func(to store.PushKind) (store.Run, error) {
		return s.LatestFinishedPush(ctx, volID, name, to)
	})
}

// newestPush returns the newest of the runs find reports for a target of kind,
// or nil when it reports none. A name this config no longer declares was a
// destination or a peer, so both count.
func newestPush(kind TargetKind, find func(store.PushKind) (store.Run, error)) (*store.Run, error) {
	kinds := []store.PushKind{store.PushToDestination, store.PushToPeer}
	switch kind {
	case KindDestination:
		kinds = kinds[:1]
	case KindNode:
		kinds = kinds[1:]
	}
	var newest *store.Run
	for _, to := range kinds {
		run, err := find(to)
		if store.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if newest == nil || run.ID > newest.ID {
			newest = &run
		}
	}
	return newest, nil
}

// coverageAge is the age of lastSync, or nil when there is none. For a target
// this node syncs to, a sync from before the destination's last reset counts
// as none.
func coverageAge(ctx context.Context, s *store.Store, t TargetStatus, lastSync *store.Run, now time.Time) (*time.Duration, error) {
	if lastSync == nil || !t.SyncTarget {
		return ageOf(lastSync, now), nil
	}
	reset, err := s.LatestDestinationResetRunID(ctx, t.Name)
	if err != nil || reset > lastSync.ID {
		return nil, err
	}
	return ageOf(lastSync, now), nil
}

// lastIndexAge returns the age of the volume's most recent successful (or
// partial) index run, or nil when it has never been indexed.
func lastIndexAge(ctx context.Context, s *store.Store, volID int64, now time.Time) (*time.Duration, error) {
	run, err := s.LatestSuccessfulIndexRun(ctx, volID)
	if store.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ageOf(&run, now), nil
}

// ageOf returns how long ago a run ended, or nil for a nil run or one that
// never recorded an end. Negative ages (clock skew) clamp to zero so a
// surface never renders "-3s ago".
func ageOf(run *store.Run, now time.Time) *time.Duration {
	if run == nil || !run.EndedAtNs.Valid {
		return nil
	}
	d := now.Sub(time.Unix(0, run.EndedAtNs.Int64))
	if d < 0 {
		d = 0
	}
	return &d
}

// evidenceAge returns how long ago a durability component was last
// verified, or nil when the instant is unknown (NULL verified_at_ns).
// Clamped at zero for clock skew, matching ageOf.
func evidenceAge(verifiedAtNs sql.NullInt64, now time.Time) *time.Duration {
	if !verifiedAtNs.Valid {
		return nil
	}
	return ageSince(verifiedAtNs.Int64, now)
}

// ageSince returns how long ago an ns-timestamp was, clamped at zero for
// clock skew like ageOf. Never nil — the caller has an instant.
func ageSince(ns int64, now time.Time) *time.Duration {
	d := now.Sub(time.Unix(0, ns))
	if d < 0 {
		d = 0
	}
	return &d
}

// targetKind classifies a target name against this node's config.
func targetKind(cfg *config.Config, name string) TargetKind {
	if _, ok := cfg.Nodes[name]; ok {
		return KindNode
	}
	if _, ok := cfg.Destinations[name]; ok {
		return KindDestination
	}
	return KindRelayed
}

// contains reports whether name appears in names.
func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}
