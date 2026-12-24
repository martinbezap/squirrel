package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// VerifyFailure is what stands against a destination after a `verify` pass
// over it that did not end in success.
type VerifyFailure struct {
	Reason       string
	RecordedAtNs int64
	// FoundLoss is set when the pass counted something missing or changed,
	// or the destination still lacks a copy it lost of a file on this
	// machine.
	FoundLoss bool
	// aboutFiles is set when only a pass with nothing unchecked can answer.
	aboutFiles bool
}

var lossCounted = regexp.MustCompile(`(missing|mismatched|changed)=[1-9]`)

// verifyRecord is one verify pass that is no longer running, or one
// destination reset.
type verifyRecord struct {
	transition, note, status, reason string
	startedAtNs, recordedAtNs        int64
}

// StandingVerifyFailures returns the standing verify failure of each
// destination that has one, keyed by destination name. A pass that did not
// succeed sets it, and a reset of the destination drops it. A successful pass
// drops it when it started after the failure was recorded, left nothing
// unchecked if the failure is about files, and the destination holds again
// every copy it lost of a file on this machine.
func (s *Store) StandingVerifyFailures(ctx context.Context) (map[string]VerifyFailure, error) {
	records, err := s.verifyAndResetRecords(ctx)
	if err != nil {
		return nil, fmt.Errorf("list verify passes: %w", err)
	}
	lacking, err := s.destinationsLackingLocalContent(ctx)
	if err != nil {
		return nil, err
	}
	standing := map[string]VerifyFailure{}
	for _, r := range records {
		destination := noteDestination(r.note)
		before := standing[destination]
		unchecked := !strings.Contains(r.note, " unchecked=0 ")
		foundLoss := lossCounted.MatchString(r.note)
		switch {
		case r.transition == TransitionResetDestination:
			delete(standing, destination)
		case r.status != RunStatusSuccess:
			standing[destination] = VerifyFailure{
				Reason: r.reason, RecordedAtNs: r.recordedAtNs, FoundLoss: foundLoss || lacking[destination],
				aboutFiles: before.aboutFiles || foundLoss || unchecked,
			}
		case r.startedAtNs > before.RecordedAtNs && (!before.aboutFiles || !unchecked) && !lacking[destination]:
			delete(standing, destination)
		}
	}
	return standing, nil
}

// verifyAndResetRecords returns every verify pass that is no longer running
// and every destination reset, in the order they were recorded.
func (s *Store) verifyAndResetRecords(ctx context.Context) ([]verifyRecord, error) {
	return queryRows(ctx, s.db, `
		SELECT a.transition, a.note, r.status, COALESCE(r.error, ''), r.started_at_ns, a.at_ns
		FROM runs_audit a JOIN runs r ON r.id = a.run_id
		WHERE a.transition IN (?, ?) AND r.status <> ?
		ORDER BY a.id
	`, func(sc rowScanner) (verifyRecord, error) {
		var r verifyRecord
		err := sc.Scan(&r.transition, &r.note, &r.status, &r.reason, &r.startedAtNs, &r.recordedAtNs)
		return r, err
	}, TransitionVerifyDestination, TransitionResetDestination, RunStatusRunning)
}

// noteDestination reads the destination a verify or reset note opens with. A
// reset note quotes the name.
func noteDestination(note string) string {
	name, _, _ := strings.Cut(strings.TrimPrefix(note, "destination="), " ")
	return strings.Trim(name, `"`)
}
