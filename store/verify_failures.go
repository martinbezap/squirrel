package store

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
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
	// FoundLoss is set when the pass counted something missing or changed, and
	// Unfinished when it ended before it had checked.
	FoundLoss, Unfinished bool
	// aboutFiles is set when only a pass with nothing unchecked can answer.
	aboutFiles bool
}

var lossCounted = regexp.MustCompile(`(missing|mismatched|changed)=[1-9]`)

// verifyRecord is one verify pass that is no longer running, one destination
// reset, one recovery of the index, or one alarm that tombstones ended.
type verifyRecord struct {
	transition, note, status, reason string
	runID, startedAtNs, recordedAtNs int64
}

// VerifyHistory is what the recorded verify passes, destination resets and
// recoveries say of each destination, keyed by destination name.
type VerifyHistory struct {
	// Standing holds the failure of each destination that has one.
	Standing map[string]VerifyFailure
	// Checked is when, in nanoseconds, the last successful pass started. A
	// pass that left something unchecked, or found every object and pack, or
	// every file it asked a machine about, an acknowledged loss, doesn't count
	// as one.
	Checked map[string]int64
	// Reset is the run of the last reset. Passes before it count in neither of
	// the other two.
	Reset map[string]int64
}

// VerifyHistory reads the history of every destination. A pass that did not
// succeed sets a standing failure, and so does a recovery of the index for each
// destination pushed to before that has a copy on record. A reset of the
// destination drops it. A successful pass drops it when it started after the
// failure was recorded, and left nothing unchecked if the failure is about
// files. Tombstones that end an alarm drop the failure too, since the pass that
// set it had checked everything, and date no check. The records come in the
// order they were written, so a failure dated later than a pass after it was
// recorded carries the time of a clock that was ahead, and that pass counts as
// started after it. A pass that found every object and pack an acknowledged loss
// drops nothing. dropFailuresWithoutCopies says which failures go without one.
func (s *Store) VerifyHistory(ctx context.Context) (VerifyHistory, error) {
	records, err := s.verifyAndResetRecords(ctx)
	if err != nil {
		return VerifyHistory{}, fmt.Errorf("list verify passes: %w", err)
	}
	h := VerifyHistory{Standing: map[string]VerifyFailure{}, Checked: map[string]int64{}, Reset: map[string]int64{}}
	for _, r := range records {
		if r.transition == TransitionRecoverIndex {
			if err := s.addRecovered(ctx, h.Standing, r); err != nil {
				return VerifyHistory{}, err
			}
			continue
		}
		h.add(r)
	}
	if err := s.dropFailuresWithoutCopies(ctx, h.Standing); err != nil {
		return VerifyHistory{}, err
	}
	return h, nil
}

func (h VerifyHistory) add(r verifyRecord) {
	destination := noteDestination(r.note)
	before := h.Standing[destination]
	unchecked := !strings.Contains(r.note, " unchecked=0 ")
	foundLoss := lossCounted.MatchString(r.note)
	switch {
	case r.transition == TransitionResetDestination:
		delete(h.Standing, destination)
		delete(h.Checked, destination)
		h.Reset[destination] = r.runID
	case r.transition == TransitionAlarmClear:
		delete(h.Standing, destination)
	case r.status != RunStatusSuccess:
		h.Standing[destination] = VerifyFailure{
			Reason: r.reason, RecordedAtNs: r.recordedAtNs, FoundLoss: foundLoss, Unfinished: r.status == RunStatusFailed,
			aboutFiles: before.aboutFiles || foundLoss || unchecked,
		}
	case onlyAcknowledged(r.note, "objects", "packs"):
	default:
		if !unchecked && !onlyAcknowledged(r.note, "offloaded") {
			h.Checked[destination] = r.startedAtNs
		}
		after := r.startedAtNs > before.RecordedAtNs || before.RecordedAtNs > r.recordedAtNs
		if after && (!before.aboutFiles || !unchecked) {
			delete(h.Standing, destination)
		}
	}
}

// onlyAcknowledged reports whether all that the pass of note counts under
// fields is a loss an operator acknowledged, which it counts as still_lost.
func onlyAcknowledged(note string, fields ...string) bool {
	count := func(field string) int {
		_, after, _ := strings.Cut(note, " "+field+"=")
		value, _, _ := strings.Cut(after, " ")
		n, _ := strconv.Atoi(value)
		return n
	}
	total := 0
	for _, field := range fields {
		total += count(field)
	}
	acknowledged := count("still_lost")
	return acknowledged > 0 && acknowledged == total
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

// dropFailuresWithoutCopies takes out each failure that has no copy left to be
// about. A recovery goes where no copy is on record that a verify would check.
// Every failure goes where all copies on record are losses that somebody
// accepted, no alarm stands and none of the lost contents is a file on disk. The
// records of every layout count, whatever the config says the destination is.
// One query per destination keeps the cost from growing with the number of runs.
func (s *Store) dropFailuresWithoutCopies(ctx context.Context, standing map[string]VerifyFailure) error {
	for destination, failure := range standing {
		var drop bool
		if err := s.db.QueryRowContext(ctx, `
			WITH copies AS NOT MATERIALIZED (
				SELECT content_id, loss_acknowledged_at_ns IS NULL AS unaccepted, 1 AS checkable FROM remote_objects WHERE destination = ?1
				UNION ALL SELECT content_id, loss_acknowledged_at_ns IS NULL, 1 FROM remote_packs JOIN pack_members USING (pack_id) WHERE destination = ?1
				UNION ALL SELECT content_id, state <> 'lost' OR NOT `+lossReported+`, state IN ('live', 'displaced') FROM remote_paths WHERE destination = ?1)
			SELECT CASE WHEN ?2 AND NOT EXISTS (SELECT 1 FROM copies WHERE checkable) THEN 1
				WHEN EXISTS (SELECT 1 FROM remote_paths WHERE destination = ?1 AND state IN ('committing', 'live'))
				  OR EXISTS (SELECT 1 FROM destination_alarms WHERE destination = ?1)
				  OR EXISTS (SELECT 1 FROM copies c WHERE unaccepted OR EXISTS (SELECT 1 FROM files f WHERE f.content_id = c.content_id AND f.status = 'present')) THEN 0
				ELSE EXISTS (SELECT 1 FROM copies) END
		`, destination, failure.Recovered).Scan(&drop); err != nil {
			return fmt.Errorf("look up the copies recorded on %q: %w", destination, err)
		}
		if drop {
			delete(standing, destination)
		}
	}
	return nil
}

// verifyAndResetRecords returns every verify pass that is no longer running,
// every destination reset, every recovery and every alarm that a tombstone run
// ended, in the order they were recorded.
func (s *Store) verifyAndResetRecords(ctx context.Context) ([]verifyRecord, error) {
	return queryRows(ctx, s.db, `
		SELECT a.transition, a.note, r.status, COALESCE(r.error, ''), r.id, r.started_at_ns, a.at_ns
		FROM runs_audit a JOIN runs r ON r.id = a.run_id
		WHERE r.status <> ? AND (a.transition IN (?, ?, ?)
		    OR a.transition = ? AND EXISTS (SELECT 1 FROM runs_audit t WHERE t.run_id = a.run_id AND t.transition = ?))
		ORDER BY a.id
	`, func(sc rowScanner) (verifyRecord, error) {
		var r verifyRecord
		err := sc.Scan(&r.transition, &r.note, &r.status, &r.reason, &r.runID, &r.startedAtNs, &r.recordedAtNs)
		return r, err
	}, RunStatusRunning, TransitionVerifyDestination, TransitionResetDestination, TransitionRecoverIndex,
		TransitionAlarmClear, TransitionTombstone)
}

// noteDestination reads the destination a verify or reset note opens with. A
// reset note quotes the name.
func noteDestination(note string) string {
	name, _, _ := strings.Cut(strings.TrimPrefix(note, "destination="), " ")
	return strings.Trim(name, `"`)
}
