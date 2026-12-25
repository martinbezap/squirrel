package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// VerifyFailure is what stands against a destination until a `verify` pass over
// it succeeds: a pass that did not, or an index installed from a snapshot.
type VerifyFailure struct {
	Reason       string
	RecordedAtNs int64
	// Recovered is set when all that stands against the destination is that the
	// index was installed from a snapshot.
	Recovered bool
	// FoundLoss is set when the pass counted something missing or changed.
	FoundLoss bool
	// aboutFiles is set when only a pass with nothing unchecked can answer.
	aboutFiles bool
}

var lossCounted = regexp.MustCompile(`(missing|mismatched|changed)=[1-9]`)

// verifyRecord is one verify pass that is no longer running, one destination
// reset, or one recovery of the index.
type verifyRecord struct {
	transition, note, status, reason string
	runID, startedAtNs, recordedAtNs int64
}

// StandingVerifyFailures returns the standing verify failure of each
// destination that has one, keyed by destination name. A pass that did not
// succeed sets it, and so does a recovery of the index for each destination
// pushed to before that has a copy on record. A reset of the destination drops
// it. A successful pass drops it when it started after the failure was
// recorded, and left nothing unchecked if the failure is about files.
func (s *Store) StandingVerifyFailures(ctx context.Context) (map[string]VerifyFailure, error) {
	records, err := s.verifyAndResetRecords(ctx)
	if err != nil {
		return nil, fmt.Errorf("list verify passes: %w", err)
	}
	standing := map[string]VerifyFailure{}
	for _, r := range records {
		if r.transition == TransitionRecoverIndex {
			if err := s.addRecovered(ctx, standing, r); err != nil {
				return nil, err
			}
			continue
		}
		destination := noteDestination(r.note)
		before := standing[destination]
		unchecked := !strings.Contains(r.note, " unchecked=0 ")
		foundLoss := lossCounted.MatchString(r.note)
		switch {
		case r.transition == TransitionResetDestination:
			delete(standing, destination)
		case r.status != RunStatusSuccess:
			standing[destination] = VerifyFailure{
				Reason: r.reason, RecordedAtNs: r.recordedAtNs, FoundLoss: foundLoss,
				aboutFiles: before.aboutFiles || foundLoss || unchecked,
			}
		case r.startedAtNs > before.RecordedAtNs && (!before.aboutFiles || !unchecked):
			delete(standing, destination)
		}
	}
	if err := s.dropRecoveredWithoutCopies(ctx, standing); err != nil {
		return nil, err
	}
	return standing, nil
}

// addRecovered enters each destination this node had pushed to before the
// recovery r. What already stands against a destination stays.
func (s *Store) addRecovered(ctx context.Context, standing map[string]VerifyFailure, r verifyRecord) error {
	pushed, err := queryRows(ctx, s.db, `
		SELECT DISTINCT destination FROM runs
		WHERE id < ? AND kind = ? AND status = ? AND peer_node_id IS NULL
	`, func(sc rowScanner) (destination string, err error) {
		err = sc.Scan(&destination)
		return destination, err
	}, r.runID, RunKindSync, RunStatusSuccess)
	if err != nil {
		return fmt.Errorf("list destinations pushed to before run %d: %w", r.runID, err)
	}
	for _, destination := range pushed {
		if _, ok := standing[destination]; !ok {
			standing[destination] = VerifyFailure{RecordedAtNs: r.recordedAtNs, Recovered: true}
		}
	}
	return nil
}

// dropRecoveredWithoutCopies takes out each entry of a recovery whose
// destination has no copy on record that a verify would check, so that no pass
// could end it. The records of every layout count, whatever the config says the
// destination is. One query per destination keeps the cost from growing with the
// number of runs.
func (s *Store) dropRecoveredWithoutCopies(ctx context.Context, standing map[string]VerifyFailure) error {
	for destination, failure := range standing {
		if !failure.Recovered {
			continue
		}
		var recorded bool
		if err := s.db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM remote_objects WHERE destination = ?1)
			    OR EXISTS (SELECT 1 FROM remote_packs WHERE destination = ?1)
			    OR EXISTS (SELECT 1 FROM remote_paths WHERE destination = ?1 AND state IN ('live', 'displaced'))
		`, destination).Scan(&recorded); err != nil {
			return fmt.Errorf("look up the copies recorded on %q: %w", destination, err)
		}
		if !recorded {
			delete(standing, destination)
		}
	}
	return nil
}

// verifyAndResetRecords returns every verify pass that is no longer running,
// every destination reset and every recovery, in the order they were recorded.
func (s *Store) verifyAndResetRecords(ctx context.Context) ([]verifyRecord, error) {
	return queryRows(ctx, s.db, `
		SELECT a.transition, a.note, r.status, COALESCE(r.error, ''), r.id, r.started_at_ns, a.at_ns
		FROM runs_audit a JOIN runs r ON r.id = a.run_id
		WHERE a.transition IN (?, ?, ?) AND r.status <> ?
		ORDER BY a.id
	`, func(sc rowScanner) (verifyRecord, error) {
		var r verifyRecord
		err := sc.Scan(&r.transition, &r.note, &r.status, &r.reason, &r.runID, &r.startedAtNs, &r.recordedAtNs)
		return r, err
	}, TransitionVerifyDestination, TransitionResetDestination, TransitionRecoverIndex, RunStatusRunning)
}

// noteDestination reads the destination a verify or reset note opens with. A
// reset note quotes the name.
func noteDestination(note string) string {
	name, _, _ := strings.Cut(strings.TrimPrefix(note, "destination="), " ")
	return strings.Trim(name, `"`)
}
