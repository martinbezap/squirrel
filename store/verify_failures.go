package store

import (
	"context"
	"fmt"
	"strings"
)

// VerifyFailure is a `verify` pass over a destination that did not end in
// success and that no later pass has answered.
type VerifyFailure struct {
	RunID     int64
	Reason    string
	EndedAtNs int64
}

// verifyRecord is one finished verify pass or destination reset.
type verifyRecord struct {
	VerifyFailure
	transition, note, status string
}

// StandingVerifyFailures returns the standing verify failure of each
// destination that has one, keyed by destination name. A later pass answers a
// failure when it succeeds with nothing left unchecked, and so does a reset of
// the destination, which drops the records the failure was about. Running and
// aborted passes decide nothing.
func (s *Store) StandingVerifyFailures(ctx context.Context) (map[string]VerifyFailure, error) {
	records, err := s.verifyAndResetRecords(ctx)
	if err != nil {
		return nil, fmt.Errorf("list verify passes: %w", err)
	}
	lastReset := map[string]int64{}
	for _, r := range records {
		if r.transition == TransitionResetDestination {
			destination := noteDestination(r.note)
			lastReset[destination] = max(lastReset[destination], r.RunID)
		}
	}
	failures := map[string]VerifyFailure{}
	answered := map[string]bool{}
	for _, r := range records {
		destination := noteDestination(r.note)
		switch {
		case r.transition != TransitionVerifyDestination || answered[destination] || r.RunID < lastReset[destination]:
		case r.status != RunStatusSuccess:
			failures[destination], answered[destination] = r.VerifyFailure, true
		case readEverything(r.note):
			answered[destination] = true
		}
	}
	return failures, nil
}

// verifyAndResetRecords returns every verify pass that reached an outcome and
// every destination reset, the latest recorded first.
func (s *Store) verifyAndResetRecords(ctx context.Context) ([]verifyRecord, error) {
	return queryRows(ctx, s.db, `
		SELECT a.run_id, a.transition, a.note, r.status, COALESCE(r.error, ''), r.ended_at_ns
		FROM runs_audit a JOIN runs r ON r.id = a.run_id
		WHERE a.transition IN (?, ?) AND r.status IN (?, ?, ?)
		ORDER BY a.id DESC
	`, func(sc rowScanner) (verifyRecord, error) {
		var r verifyRecord
		err := sc.Scan(&r.RunID, &r.transition, &r.note, &r.status, &r.Reason, &r.EndedAtNs)
		return r, err
	}, TransitionVerifyDestination, TransitionResetDestination,
		RunStatusSuccess, RunStatusPartial, RunStatusFailed)
}

// noteDestination reads the destination a verify or reset note opens with. A
// reset note quotes the name.
func noteDestination(note string) string {
	name, _, _ := strings.Cut(strings.TrimPrefix(note, "destination="), " ")
	return strings.Trim(name, `"`)
}

// readEverything reports whether a verify note counts nothing as unchecked.
func readEverything(note string) bool {
	for _, counter := range strings.Fields(note) {
		if unchecked, ok := strings.CutPrefix(counter, "unchecked="); ok {
			return unchecked == "0"
		}
	}
	return true
}
