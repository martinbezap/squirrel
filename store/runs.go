package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Run kinds. The runs.volume_id column is nullable so a future sync run can
// span volumes; index runs are always scoped to a single volume. Sync and
// restore runs additionally carry a non-empty runs.destination naming the
// destination or peer node; index, audit, and offload runs leave destination
// NULL. An audit run that names a volume is a walk an older version recorded;
// the others record a check or an operator's action. Offload runs record the local "remove on-disk bytes whose
// content is durable on the required destinations" operation; the files
// rows they touch flip 'present' → 'offloaded' with last_seen_run_id set
// to the offload run.
const (
	RunKindIndex   = "index"
	RunKindSync    = "sync"
	RunKindRestore = "restore"
	RunKindAudit   = "audit"
	RunKindOffload = "offload"
)

// Run statuses. A run begins in 'running' and is moved to a terminal state by
// FinishRun. 'partial' means the walk completed but some files errored.
// 'refused' means a preflight safety gate declined before the operation
// began — a missing/mismatched volume marker, a layout guard — so the refusal reaches the
// audit trail instead of living only in a caller's error (#157, F26). It is
// distinct from 'failed', which is a mid-flight failure. 'aborted' is terminal
// and records that the run was stopped before it completed: an index run whose
// context was cancelled, or a 'running' row reaped because the process that
// owned it died mid-run (the agent reaps its own orphans at startup — #157,
// F14).
const (
	RunStatusRunning = "running"
	RunStatusSuccess = "success"
	RunStatusFailed  = "failed"
	RunStatusPartial = "partial"
	RunStatusRefused = "refused"
	RunStatusAborted = "aborted"
)

// ErrAlreadyFinished is returned by FinishRun when the target run is
// already in a terminal status (success/partial/failed/refused/aborted).
// The first terminal write wins: its status, error, and ended_at_ns are
// the audit record, and a second FinishRun would silently rewrite them.
// Callers that may legitimately race a double-finish (e.g. agent/sync.go's
// handleClose firing after closeSession already finalised) detect this
// with errors.Is and fall back to a log-only path rather than treating
// it as a hard error.
var ErrAlreadyFinished = errors.New("run is already in a terminal status")

// isTerminalStatus reports whether status is one of the terminal run
// states. A row in any of these must not be re-finalised by FinishRun.
func isTerminalStatus(status string) bool {
	switch status {
	case RunStatusSuccess, RunStatusPartial, RunStatusFailed, RunStatusRefused, RunStatusAborted:
		return true
	}
	return false
}

// ownPushFilter keeps the runs of this node's own pushes among the sync runs.
// A push to a peer and one from it both name the peer as destination, and only
// the side that pushed sets shallow. A peer's row without it was received, or
// is too old to tell, and stays out. Rows with no peer pass.
const ownPushFilter = `(peer_node_id IS NULL OR shallow IS NOT NULL)`

// PushKind is what a push went to. A config can move a name from one kind to
// the other, and a push counts only for the kind it went to.
type PushKind int

const (
	// PushToDestination is a push to a configured destination.
	PushToDestination PushKind = iota + 1
	// PushToPeer is a push to a peer node.
	PushToPeer
)

// PushKindFor is the kind of push a target takes.
func PushKindFor(isDestination bool) PushKind {
	if isDestination {
		return PushToDestination
	}
	return PushToPeer
}

// runFilter keeps this node's own pushes of the kind among the sync runs.
func (k PushKind) runFilter() string {
	if k == PushToPeer {
		return `peer_node_id IS NOT NULL AND shallow IS NOT NULL`
	}
	return `peer_node_id IS NULL`
}

// Run is one entry in the runs table. VolumeID uses sql.NullInt64 because the
// column is nullable (cross-volume sync runs in the future); EndedAtNs and
// Error are likewise nullable while a run is still in-flight or finished
// without an error. Destination is NULL for index runs and required for
// sync/restore runs (enforced by a CHECK in the schema). FileCount is int64
// to match the SQLite INTEGER column. PeerNodeID and CorrelatedRunID are
// non-NULL on peer-sync runs only: the former references the peer's nodes
// row (initiator or receiver, depending on which side wrote the row), the
// latter carries the *other side's* local run id so the two halves of one
// logical sync can be joined offline.
type Run struct {
	ID          int64
	Kind        string
	VolumeID    sql.NullInt64
	Destination sql.NullString
	StartedAtNs int64
	EndedAtNs   sql.NullInt64
	Status      string
	Error       sql.NullString
	FileCount   int64
	// ChangedCount is how many files the run actually changed —
	// transferred, added, superseded, offloaded — as opposed to
	// FileCount's "files the run considered", which for destination pushes and
	// index runs also counts everything already correct or unchanged.
	// NULL (Valid=false) means unknown: rows written before v28, and runs
	// whose driver has no honest changed count to report. See Run.NoOp.
	ChangedCount    sql.NullInt64
	PeerNodeID      sql.NullInt64
	CorrelatedRunID sql.NullInt64
	// Shallow records the hashing mode of an index or audit walk: true when
	// it skipped the rehash of files with unchanged size and mtime. A
	// restore records false, and so does the initiator's row of a node sync,
	// which marks it as the side that pushed. New rows of every other sync
	// hold NULL (Valid=false); older ones may hold either value.
	Shallow sql.NullBool
}

// NoOp reports whether the run is routine steady-state noise: a clean
// success that changed nothing. It is the one rule behind both
// `squirrel runs --changes` and the TUI's `f` fold, so the CLI and the TUI
// hide exactly the same rows.
//
// A run that recorded a ChangedCount answers directly, whatever its kind.
// For the rest — history written before v28, and drivers with no honest
// count (a destination
// reset changes recorded state, not files) — it falls back to the
// FileCount == 0 heuristic. That fallback errs toward showing: FileCount
// over-counts for destination and index runs, so such a run stays visible
// rather than risking a hidden run that moved content.
func (r Run) NoOp() bool {
	if r.Status != RunStatusSuccess {
		return false
	}
	if r.ChangedCount.Valid {
		return r.ChangedCount.Int64 == 0
	}
	return r.FileCount == 0
}

// BeginRun records the start of a sync or restore run and returns its
// id. Callers must pair it with FinishRun (typically via defer with an
// error pointer or an explicit terminal call). volumeID must reference
// an existing volume; destination must be non-empty (sync/restore must
// name its destination). Index and audit kinds belong on BeginIndexRun and
// are rejected here.
func (s *Store) BeginRun(ctx context.Context, kind string, volumeID int64, destination string) (int64, error) {
	if kind == RunKindIndex || kind == RunKindAudit {
		return 0, fmt.Errorf("BeginRun: kind %q must go through BeginIndexRun so runs.shallow is recorded", kind)
	}
	var destVal sql.NullString
	if destination != "" {
		destVal = sql.NullString{String: destination, Valid: true}
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (kind, volume_id, destination, started_at_ns, status, file_count, shallow)
		VALUES (?, ?, ?, ?, 'running', 0, ?)
	`, kind, volumeID, destVal, NowNs(), sql.NullBool{Valid: kind == RunKindRestore})
	if err != nil {
		return 0, fmt.Errorf("insert run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("run last insert id: %w", err)
	}
	return id, nil
}

// BeginIndexRun is BeginRun's sibling for kind='index' or kind='audit'
// rows that additionally records whether the walk ran in shallow mode
// (skip rehash when size/mtime match). Index and audit are the only run
// kinds that walk the disk; sync and restore go through BeginRun or
// BeginSyncRunIfClear. The kind argument is validated to be one of
// the two index-shaped kinds so this entry point can't silently widen
// shallow's meaning later.
func (s *Store) BeginIndexRun(ctx context.Context, kind string, volumeID int64, shallow bool) (int64, error) {
	if kind != RunKindIndex && kind != RunKindAudit {
		return 0, fmt.Errorf("BeginIndexRun: kind must be %q or %q, got %q", RunKindIndex, RunKindAudit, kind)
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (kind, volume_id, destination, started_at_ns, status, file_count, shallow)
		VALUES (?, ?, NULL, ?, 'running', 0, ?)
	`, kind, volumeID, NowNs(), shallow)
	if err != nil {
		return 0, fmt.Errorf("insert index run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("index run last insert id: %w", err)
	}
	return id, nil
}

// beginVolumelessAuditRun inserts a 'running' kind='audit' row with NULL
// volume_id and NULL destination — the shape shared by the out-of-band
// checks that are scoped to a destination or a (volume, peer) pair rather
// than to a volume's on-disk drift history (remote-object verification and
// durability pulls). Keeping volume_id NULL deliberately holds these rows
// out of the per-volume reads (ListDriftRunsSince, which feeds the
// drift-since-last-sync handshake, and LatestSuccessfulRunsByVolumeAndKind,
// which feeds the TUI); the runs CHECK also keeps destination NULL on audit
// rows, so the subject is recorded in the run's runs_audit note instead.
// label names the operation for the insert's error messages. Callers must
// pair it with FinishRun.
func (s *Store) beginVolumelessAuditRun(ctx context.Context, label string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (kind, volume_id, destination, started_at_ns, status, file_count)
		VALUES ('audit', NULL, NULL, ?, 'running', 0)
	`, NowNs())
	if err != nil {
		return 0, fmt.Errorf("insert %s run: %w", label, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("%s run last insert id: %w", label, err)
	}
	return id, nil
}

// RecordKitCheck records a kit check that found these keys, as a finished
// kind='audit' run and its 'kit-check' note in one transaction, and returns the
// run id. No fingerprints records that every key is lost.
func (s *Store) RecordKitCheck(ctx context.Context, fingerprints []string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin kit check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	runID, err := recordAuditRunTx(ctx, tx, TransitionKitCheck, "", kitCheckKeys+strings.Join(fingerprints, ","))
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit kit check: %w", err)
	}
	return runID, nil
}

// recordAuditRunTx writes a finished kind='audit' run that names no volume, with
// the runs_audit entry of what it was and who asked, and returns the run id. The
// run of an index restore gets at least the current time in seconds as its id, so that
// the installed index counts on above the runs made after it was copied.
func recordAuditRunTx(ctx context.Context, tx *sql.Tx, transition, operator, note string) (int64, error) {
	atNs := NowNs()
	floor := int64(0)
	if transition == TransitionRecoverIndex {
		floor = clockRunIDFloor()
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO runs (id, kind, volume_id, destination, started_at_ns, ended_at_ns, status, file_count)
		VALUES (`+runIDAtLeast+`, 'audit', NULL, NULL, ?, ?, 'success', 0)
	`, floor, atNs, atNs)
	if err != nil {
		return 0, fmt.Errorf("insert %s run: %w", transition, err)
	}
	runID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("%s run last insert id: %w", transition, err)
	}
	for _, entry := range []RunAuditEntry{
		{RunID: runID, Transition: transition, Operator: operator, Note: note},
		{RunID: runID, Transition: TransitionFinish, Note: RunStatusSuccess},
	} {
		if err := appendRunAuditTx(ctx, tx, entry, atNs); err != nil {
			return 0, err
		}
	}
	return runID, nil
}

// BeginRemoteVerifyRun records the start of a remote-object verification
// pass as a kind='audit' run; the verified destination lands in the run's
// 'verify-destination' runs_audit note. See beginVolumelessAuditRun.
func (s *Store) BeginRemoteVerifyRun(ctx context.Context) (int64, error) {
	return s.beginVolumelessAuditRun(ctx, "remote-verify")
}

// BeginDurabilityPullRun records the start of an agent-scheduled durability
// pull as a kind='audit' run; the pulled volume and peer land in the run's
// 'pull-durability' runs_audit note. See beginVolumelessAuditRun.
func (s *Store) BeginDurabilityPullRun(ctx context.Context) (int64, error) {
	// "pull-durability" matches the runs_audit transition
	// (TransitionPullDurability) and the scheduler's log kind, so the run,
	// its note, and the scheduler line all correlate under one name.
	return s.beginVolumelessAuditRun(ctx, "pull-durability")
}

// BeginPeerSyncRun is BeginRun's sibling for kind='sync' rows tied to a
// peer node. It records the (peer_node_id, correlated_run_id) pair
// alongside the regular destination name (the peer's name from the
// initiator's config, or its self-name on the receiver). The
// destination column stays populated so the schema CHECK
// (kind='sync' ⇒ destination non-empty) is satisfied and the existing
// `squirrel runs` listing renders sensibly without special-casing.
func (s *Store) BeginPeerSyncRun(ctx context.Context, volumeID, peerNodeID, correlatedRunID int64, destination string) (int64, error) {
	if destination == "" {
		return 0, fmt.Errorf("BeginPeerSyncRun: destination must be non-empty")
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO runs (
			kind, volume_id, destination, started_at_ns, status, file_count,
			peer_node_id, correlated_run_id
		) VALUES ('sync', ?, ?, ?, 'running', 0, ?, ?)
	`, volumeID, destination, NowNs(), peerNodeID, correlatedRunID)
	if err != nil {
		return 0, fmt.Errorf("insert peer-sync run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("peer-sync run last insert id: %w", err)
	}
	return id, nil
}

// SetCorrelatedRunID stamps the supplied correlated id onto an
// already-open run row. Used by the initiator to record the receiver's
// run id once /v1/sync/begin returns: at BeginRun time the receiver
// hadn't yet allocated one. Returns a "no such run" error if runID is
// invalid.
//
// The update and a 'set-correlated-run-id' runs_audit row are written in
// one transaction so the overwrite-in-place correlated_run_id column
// gains an append-only trail of every value it ever held (SAFETY-AUDIT
// H6). The audit note carries the old→new ids.
func (s *Store) SetCorrelatedRunID(ctx context.Context, runID, correlatedRunID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set correlated run id %d: %w", runID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var prior sql.NullInt64
	switch err := tx.QueryRowContext(ctx,
		`SELECT correlated_run_id FROM runs WHERE id = ?`, runID).Scan(&prior); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("set correlated run id: no run with id %d", runID)
	case err != nil:
		return fmt.Errorf("set correlated run id read prior: %w", err)
	}

	atNs := NowNs()
	if _, err := tx.ExecContext(ctx,
		`UPDATE runs SET correlated_run_id = ? WHERE id = ?`,
		correlatedRunID, runID); err != nil {
		return fmt.Errorf("set correlated run id: %w", err)
	}
	note := fmt.Sprintf("%s->%d", nullInt64Label(prior), correlatedRunID)
	if err := appendRunAuditTx(ctx, tx,
		RunAuditEntry{RunID: runID, Transition: TransitionSetCorrelatedRunID, Note: note}, atNs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set correlated run id %d: %w", runID, err)
	}
	return nil
}

// nullInt64Label renders a nullable int for an audit note: the decimal
// value when set, or the literal "none" when NULL (the pre-correlation
// state). Keeps the old→new note legible without a sql.NullInt64 dump.
func nullInt64Label(v sql.NullInt64) string {
	if !v.Valid {
		return "none"
	}
	return fmt.Sprintf("%d", v.Int64)
}

// FinishRun records the terminal state of a run whose caller has no
// changed-file count to state: a run reaped by `runs fail`, a preflight
// refusal or a failure that never got as far as moving anything, a driver
// whose tool reports no such number. runs.changed_count is left NULL
// ("unknown"), which keeps the row in Run.NoOp's conservative file_count
// fallback rather than folding it away on a fabricated zero. Callers that
// do know must use FinishRunChanged, or a genuine no-op stays on screen.
//
// See FinishRunChanged for the shared contract (guarded transition,
// runs_audit row, error semantics).
func (s *Store) FinishRun(ctx context.Context, runID int64, status string, errMsg string, fileCount int64) error {
	return s.finishRun(ctx, runID, status, errMsg, fileCount, sql.NullInt64{})
}

// runNotEnded holds while the run it takes as its parameter has not ended. A
// statement by which a run vouches for something carries it, so a run ended
// from outside vouches for nothing more. Run 0, of a pass that has recorded
// none, holds it.
const runNotEnded = `NOT EXISTS (SELECT 1 FROM runs WHERE id = ? AND ended_at_ns IS NOT NULL)`

// FinishRunChanged is FinishRun for the drivers that know how many files
// their run actually changed: the transferred count for a mirror push, the
// manifest delta and anything sent beyond it for a packed push, the receiver-verified
// paths for a peer sync, added+modified for an index walk, the offloaded
// count for an offload. changedCount is recorded alongside fileCount so a
// clean run that changed nothing reads as the no-op it is regardless of
// kind (#182).
func (s *Store) FinishRunChanged(ctx context.Context, runID int64, status string, errMsg string, fileCount, changedCount int64) error {
	return s.finishRun(ctx, runID, status, errMsg, fileCount,
		sql.NullInt64{Int64: changedCount, Valid: true})
}

// finishRun records the terminal state of a run. errMsg is stored as NULL
// when empty. fileCount should be the total number of files the run touched
// (added + modified + unchanged) so the runs table doubles as a coarse audit
// log without needing to scan files; changedCount narrows that to the files
// the run actually changed, or is invalid when the caller cannot say.
//
// The transition is guarded: a row already in a terminal status
// (success/partial/failed) is never re-finalised — the first terminal
// write wins and FinishRun returns ErrAlreadyFinished (matchable via
// errors.Is) without touching the row. This protects the audit trail
// from a double-finish bug or a buggy retry silently rewriting the
// original status, error, and ended-at timestamp. A runID matching no
// row returns a plain "no such run" error so a stuck 'running' row is
// never left behind silently.
//
// The status update and a 'finish' runs_audit row are written in one
// transaction so the append-only transition log can't diverge from the
// run row. The audit note carries the resulting status.
func (s *Store) finishRun(ctx context.Context, runID int64, status string, errMsg string, fileCount int64, changedCount sql.NullInt64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin finish run %d: %w", runID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var current string
	switch err := tx.QueryRowContext(ctx, `SELECT status FROM runs WHERE id = ?`, runID).Scan(&current); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("finish run %d: no such run", runID)
	case err != nil:
		return fmt.Errorf("finish run %d read status: %w", runID, err)
	}
	if isTerminalStatus(current) {
		return fmt.Errorf("finish run %d (status %s): %w", runID, current, ErrAlreadyFinished)
	}

	atNs := NowNs()
	var errVal sql.NullString
	if errMsg != "" {
		errVal = sql.NullString{String: errMsg, Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs SET ended_at_ns = ?, status = ?, error = ?, file_count = ?, changed_count = ?
		WHERE id = ?
	`, atNs, status, errVal, fileCount, changedCount, runID); err != nil {
		return fmt.Errorf("finish run %d: %w", runID, err)
	}
	if err := appendRunAuditTx(ctx, tx,
		RunAuditEntry{RunID: runID, Transition: TransitionFinish, Note: status}, atNs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit finish run %d: %w", runID, err)
	}
	return nil
}

// ListRunsOpts filters and shapes the result of ListRuns. The zero value
// returns every run, oldest first, with no cap.
type ListRunsOpts struct {
	// VolumeID, when non-nil, restricts results to runs against that volume.
	// A nil VolumeID returns runs across every volume (including any future
	// cross-volume sync runs, which have a NULL volume_id).
	VolumeID *int64
	// Limit caps the result count. Zero (or negative) means no cap.
	Limit int
	// Descending sorts by id descending (most recent first). Defaults to
	// ascending so callers that walk history get start-order chronological
	// output without thinking about it.
	Descending bool
}

// runColumns is the fixed projection for every read of a runs row. Keeps
// the scan order in lockstep with the query order; adding a column means
// editing one place.
const runColumns = `id, kind, volume_id, destination, started_at_ns, ended_at_ns, status, error, file_count, changed_count, peer_node_id, correlated_run_id, shallow`

func scanRun(scan func(...any) error) (Run, error) {
	var r Run
	err := scan(&r.ID, &r.Kind, &r.VolumeID, &r.Destination, &r.StartedAtNs, &r.EndedAtNs,
		&r.Status, &r.Error, &r.FileCount, &r.ChangedCount, &r.PeerNodeID, &r.CorrelatedRunID, &r.Shallow)
	return r, err
}

// scanRunRow adapts scanRun to the func(rowScanner) (T, error) shape
// queryRows expects, so the runs list-reads share one collection loop.
func scanRunRow(s rowScanner) (Run, error) {
	return scanRun(s.Scan)
}

// ListRuns returns runs matching opts. See ListRunsOpts for filter and
// ordering semantics.
func (s *Store) ListRuns(ctx context.Context, opts ListRunsOpts) ([]Run, error) {
	query := `SELECT ` + runColumns + ` FROM runs`
	var args []any
	if opts.VolumeID != nil {
		query += ` WHERE volume_id = ?`
		args = append(args, *opts.VolumeID)
	}
	if opts.Descending {
		query += ` ORDER BY id DESC`
	} else {
		query += ` ORDER BY id`
	}
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	return queryRows(ctx, s.db, query, scanRunRow, args...)
}

// ListRunsByPeer returns kind='sync' runs whose peer_node_id matches
// peerNodeID, most recent first. limit caps the result count; zero (or
// negative) returns every match. Provided so CLIs that surface per-peer
// run history don't reach into the runs table directly.
func (s *Store) ListRunsByPeer(ctx context.Context, peerNodeID int64, limit int) ([]Run, error) {
	query := `SELECT ` + runColumns + ` FROM runs
	          WHERE kind = 'sync' AND peer_node_id = ?
	          ORDER BY id DESC`
	args := []any{peerNodeID}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	return queryRows(ctx, s.db, query, scanRunRow, args...)
}

// GetRun returns the run with the given id, or sql.ErrNoRows.
func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ?`, id)
	return scanRun(row.Scan)
}

// CountFilesFirstSeenByRunWithPathPrefix returns a map from run id to
// the number of files rows that run first-saw under pathPrefix. The
// path prefix is escaped against LIKE metacharacters by the helper —
// callers pass the directory name as plain text (no trailing slash,
// no wildcards). The map only carries entries for runs with non-zero
// matches; absent keys mean zero.
//
// `squirrel runs` uses this to render the CONFLICTS column without a
// per-run query (every conflict inserts one row under
// .squirrel-conflicts/run-<id>/, so the prefix count is the conflict
// count). The pathPrefix is passed in so the store stays decoupled
// from the sync-package directory naming convention.
func (s *Store) CountFilesFirstSeenByRunWithPathPrefix(ctx context.Context, runIDs []int64, pathPrefix string) (map[int64]int, error) {
	out := make(map[int64]int, len(runIDs))
	// Batch the id set: each query binds len(chunk)+2 parameters, so an
	// unbatched call over a large peer-sync history would overflow SQLite's
	// bound-parameter cap (SQLITE_MAX_VARIABLE_NUMBER) and fail with "too
	// many SQL variables". 400 keeps every query well under any cap.
	const idsPerQuery = 400
	for start := 0; start < len(runIDs); start += idsPerQuery {
		end := start + idsPerQuery
		if end > len(runIDs) {
			end = len(runIDs)
		}
		if err := s.countFilesFirstSeenChunk(ctx, runIDs[start:end], pathPrefix, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// countFilesFirstSeenChunk runs the grouped count for one id batch and folds
// the results into out. Non-zero counts only; absent keys mean zero.
func (s *Store) countFilesFirstSeenChunk(ctx context.Context, runIDs []int64, pathPrefix string, out map[int64]int) error {
	if len(runIDs) == 0 {
		return nil
	}
	placeholders := strings.Repeat("?,", len(runIDs)-1) + "?"
	args := make([]any, 0, len(runIDs)+2)
	for _, id := range runIDs {
		args = append(args, id)
	}
	args = append(args, pathPrefix, escapeLikePrefix(pathPrefix)+"/%")
	rows, err := s.db.QueryContext(ctx,
		`SELECT f.first_seen_run_id, COUNT(*) FROM files f
		 JOIN folders fo ON fo.id = f.folder_id
		 WHERE f.first_seen_run_id IN (`+placeholders+`)
		   AND (fo.path = ? OR fo.path LIKE ? ESCAPE '\')
		 GROUP BY f.first_seen_run_id`, args...)
	if err != nil {
		return fmt.Errorf("count files by run: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return fmt.Errorf("scan count row: %w", err)
		}
		out[id] = n
	}
	return rows.Err()
}

// escapeLikePrefix escapes %, _ and \ in s so it can be embedded into a
// SQL LIKE pattern without matching wildcards in the supplied prefix.
// The companion ESCAPE '\' clause on the query consumes the escapes.
func escapeLikePrefix(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '%' || c == '_' || c == '\\' {
			b = append(b, '\\')
		}
		b = append(b, c)
	}
	return string(b)
}

// ListDriftRunsSince returns, oldest first, every run on the volume started
// after sinceNs that looked for damage: an index that read every file, and the
// audit walks older versions recorded. The peer-sync handshake surfaces what
// they found to initiators.
func (s *Store) ListDriftRunsSince(ctx context.Context, volumeID int64, sinceNs int64) ([]Run, error) {
	return queryRows(ctx, s.db,
		`SELECT `+runColumns+` FROM runs
		 WHERE (kind = 'audit' OR kind = 'index' AND shallow = 0) AND volume_id = ? AND started_at_ns > ?
		 ORDER BY id`,
		scanRunRow, volumeID, sinceNs)
}

// CountModifiedFilesByRun returns the number of files rows whose
// first_seen_run_id is the given runID and that have a prior superseded
// row at the same (folder_id, name). This is the "the bytes changed
// during this run" count, derivable without an audit-specific schema
// column because the supersede chain already records the prior content.
// Returns 0 when no such rows exist (a clean audit). New content at a
// path never seen before (no prior superseded row) is *not* counted —
// that is an addition, not a modification.
func (s *Store) CountModifiedFilesByRun(ctx context.Context, runID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM files f
		 WHERE f.first_seen_run_id = ? AND f.status = 'present'
		   AND EXISTS (
		       SELECT 1 FROM files p
		       WHERE p.folder_id = f.folder_id AND p.name = f.name
		         AND p.status = 'superseded'
		   )`, runID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count modified by run %d: %w", runID, err)
	}
	return n, nil
}

// CountMissingFilesByRun returns the number of files rows whose status
// is 'missing' and whose last_seen_run_id equals runID — i.e. the rows
// MarkMissing flipped to missing during runID. Relies on the contract
// that MarkMissing stamps last_seen_run_id on the flip; together with
// CountModifiedFilesByRun it gives the "modified + missing" pair the
// drift-detection handshake (#17) surfaces.
func (s *Store) CountMissingFilesByRun(ctx context.Context, runID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM files
		 WHERE status = 'missing' AND last_seen_run_id = ?`, runID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count missing by run %d: %w", runID, err)
	}
	return n, nil
}

// SyncRunSpec captures the columns BeginSyncRunIfClear writes onto a
// kind='sync' row. PeerNodeID and CorrelatedRunID are zero values
// (sql.NullInt64{Valid: false}) for destination syncs and carry the peer
// linkage for node syncs. Destination is exact-match against the same
// string the guard query checks (destination name, or peer node name from
// the initiator's config).
type SyncRunSpec struct {
	VolumeID        int64
	Destination     string
	PeerNodeID      sql.NullInt64
	CorrelatedRunID sql.NullInt64
}

// BeginSyncRunIfClear atomically inserts a 'running' kind='sync' row for
// (volume, destination) iff no sync of the same pair and no index or
// audit run on the volume is currently in flight. The check and the
// insert run inside a single BEGIN IMMEDIATE transaction (the store's
// DSN sets `_txlock=immediate`), so two concurrent callers cannot both
// observe "no running run" and both insert — the second one's
// transaction sees the first one's row and returns it as the blocker.
//
// Cross-kind exclusion: an in-flight index or audit run on the volume
// blocks a sync. A sync advances the destination's durability vector from
// the present set its own enumeration captured; an index or audit
// committing a new present row concurrently would otherwise let that
// advance claim durability for content the sync never transferred. The
// block is one-directional — a running sync does NOT block a new index
// (see BeginIndexRunIfClear for why) — so the guard lives only on the
// sync side. Syncs to *different* destinations stay free to overlap —
// they touch disjoint vectors.
//
// A sync another machine sends here blocks only a push to that machine. A
// push to another target can start while it runs, and offload keeps what it
// commits until a later push.
//
// An in-flight offload also blocks: offload unlinks on-disk bytes the sync
// is enumerating, and offload itself blocks on every kind, so the sync and
// index gates name it too to keep the exclusion symmetric.
//
// Returns (newID, nil, nil) when the row was inserted; (0, &blocker,
// nil) when refused — the caller is expected to render a diagnostic
// using the blocker's id and started_at_ns. Stale rows from crashed
// runs keep blocking here until cleared via `runs fail` (#37); the
// agent's scheduler (#39) uses the same call so CLI and scheduler
// share one gate.
func (s *Store) BeginSyncRunIfClear(ctx context.Context, spec SyncRunSpec) (int64, *Run, error) {
	if spec.Destination == "" {
		return 0, nil, fmt.Errorf("BeginSyncRunIfClear: destination must be non-empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("begin sync-run tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE status = 'running' AND volume_id = ?
		  AND (
		    (kind = 'sync' AND destination = ?)
		    OR kind IN ('index', 'audit', 'offload')
		  )
		ORDER BY id LIMIT 1
	`, spec.VolumeID, spec.Destination)
	blocker, scanErr := scanRun(row.Scan)
	if scanErr == nil {
		return 0, &blocker, nil
	}
	if !errors.Is(scanErr, sql.ErrNoRows) {
		return 0, nil, fmt.Errorf("check running sync: %w", scanErr)
	}

	id, err := insertSyncRun(ctx, tx.ExecContext, spec)
	if err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, fmt.Errorf("commit sync run: %w", err)
	}
	return id, nil, nil
}

// BeginRefusedSyncRun inserts the row BeginSyncRunIfClear would, past its
// concurrency gate, for a push refused before it transfers anything. The
// caller finishes it at once.
func (s *Store) BeginRefusedSyncRun(ctx context.Context, spec SyncRunSpec) (int64, error) {
	return insertSyncRun(ctx, s.db.ExecContext, spec)
}

func insertSyncRun(ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error), spec SyncRunSpec) (int64, error) {
	res, err := exec(ctx, `
		INSERT INTO runs (
			kind, volume_id, destination, started_at_ns, status, file_count,
			peer_node_id, correlated_run_id, shallow
		) VALUES ('sync', ?, ?, ?, 'running', 0, ?, ?, ?)
	`, spec.VolumeID, spec.Destination, NowNs(), spec.PeerNodeID, spec.CorrelatedRunID,
		sql.NullBool{Valid: spec.PeerNodeID.Valid})
	if err != nil {
		return 0, fmt.Errorf("insert sync run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("sync run last insert id: %w", err)
	}
	return id, nil
}

// BeginIndexRunIfClear atomically inserts a 'running' kind='index' or
// kind='audit' row for volumeID iff no index-, audit-, or offload-kind
// run is currently in flight against the same volume. Symmetric to
// BeginSyncRunIfClear (BEGIN IMMEDIATE + check + insert in one tx) so
// two concurrent callers cannot both observe "no running run" and both
// insert. Cross-kind: an in-flight 'index' blocks a new 'audit' and
// vice versa because both walk the volume and call MarkMissing with
// their own run-id — letting them overlap is exactly the bug this
// guards against. An in-flight offload blocks too: it unlinks bytes the
// walk would otherwise observe and flip, and offload defers to every
// kind, so the block is symmetric.
//
// A running sync does not block an index here, while a running index
// does block a new sync (BeginSyncRunIfClear). The asymmetry is
// deliberate: the sync's durability advance is pinned to the present-set
// snapshot it captured at the start (AdvanceDestinationVectorTo), so an
// index committing rows mid-sync cannot be folded into that advance, and
// the agent scheduler's invariant of always indexing before a sync would
// otherwise wedge whenever an unrelated sync is in flight. The guard
// that matters for soundness — keeping an index from mutating the tree
// while a sync captures its enumeration — lives on the sync side.
//
// Returns (newID, nil, nil) when the row was inserted; (0, &blocker,
// nil) when refused. Stale rows from crashed runs keep blocking here
// until cleared via `runs fail` (#37), same recovery story as sync.
func (s *Store) BeginIndexRunIfClear(ctx context.Context, kind string, volumeID int64, shallow bool) (int64, *Run, error) {
	if kind != RunKindIndex && kind != RunKindAudit {
		return 0, nil, fmt.Errorf("BeginIndexRunIfClear: kind must be %q or %q, got %q", RunKindIndex, RunKindAudit, kind)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("begin index-run tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE kind IN ('index', 'audit', 'offload') AND status = 'running'
		  AND volume_id = ?
		ORDER BY id LIMIT 1
	`, volumeID)
	blocker, scanErr := scanRun(row.Scan)
	if scanErr == nil {
		return 0, &blocker, nil
	}
	if !errors.Is(scanErr, sql.ErrNoRows) {
		return 0, nil, fmt.Errorf("check running index/audit: %w", scanErr)
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO runs (kind, volume_id, destination, started_at_ns, status, file_count, shallow)
		VALUES (?, ?, NULL, ?, 'running', 0, ?)
	`, kind, volumeID, NowNs(), shallow)
	if err != nil {
		return 0, nil, fmt.Errorf("insert index run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, nil, fmt.Errorf("index run last insert id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, fmt.Errorf("commit index run: %w", err)
	}
	return id, nil, nil
}

// BeginOffloadRunIfClear atomically inserts a 'running' kind='offload'
// row for volumeID iff no run of any kind is currently in flight
// against the volume. Offload is the one operation that deletes user
// data, so it defers to everything else touching the volume: a
// concurrent index or audit would race its walk against the unlinks,
// and a concurrent sync or restore could rewrite a file between the
// pre-unlink verification and the unlink. Same BEGIN IMMEDIATE
// check+insert shape as BeginSyncRunIfClear; stale 'running' rows from
// crashed runs keep blocking until cleared via `runs fail`.
//
// Returns (newID, nil, nil) when the row was inserted; (0, &blocker,
// nil) when refused.
func (s *Store) BeginOffloadRunIfClear(ctx context.Context, volumeID int64) (int64, *Run, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("begin offload-run tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE status = 'running' AND volume_id = ?
		ORDER BY id LIMIT 1
	`, volumeID)
	blocker, scanErr := scanRun(row.Scan)
	if scanErr == nil {
		return 0, &blocker, nil
	}
	if !errors.Is(scanErr, sql.ErrNoRows) {
		return 0, nil, fmt.Errorf("check running runs: %w", scanErr)
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO runs (kind, volume_id, destination, started_at_ns, status, file_count, shallow)
		VALUES ('offload', ?, NULL, ?, 'running', 0, 0)
	`, volumeID, NowNs())
	if err != nil {
		return 0, nil, fmt.Errorf("insert offload run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, nil, fmt.Errorf("offload run last insert id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, fmt.Errorf("commit offload run: %w", err)
	}
	return id, nil, nil
}

// LatestSuccessfulIndexRun returns the most recent index run for the given
// volume that finished in status 'success' or 'partial'. Used by the sync
// command as a prerequisite check: refusing to sync a volume that has never
// been indexed protects the user from pushing stale or untracked state.
// Returns sql.ErrNoRows when no such run exists.
func (s *Store) LatestSuccessfulIndexRun(ctx context.Context, volumeID int64) (Run, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE kind = 'index' AND volume_id = ?
		  AND status IN ('success','partial')
		ORDER BY id DESC LIMIT 1
	`, volumeID)
	return scanRun(row.Scan)
}

// finishedStatuses are the statuses that consume a cadence window. The
// scheduler (#39) computes `now - last_finished` to decide whether a
// cadence-driven run is due: per the issue's failure-policy (no special retry,
// the next tick re-evaluates), a 'refused' run counts like any other — it backs
// the scheduler off a dead destination (a missing marker, an un-bootstrapped
// repository) instead of re-minting an identical refusal every tick. 'aborted'
// is deliberately excluded: a run stopped mid-flight never completed, so the
// cadence should re-attempt rather than treat it as a finished window.
const finishedStatuses = `status IN ('success','partial','failed','refused')`

// LatestFinishedRun returns the most recent terminal-status run of a kind that
// names no destination (index, audit) on the volume, or sql.ErrNoRows.
func (s *Store) LatestFinishedRun(ctx context.Context, kind string, volumeID int64) (Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+`
		 FROM runs
		 WHERE kind = ? AND volume_id = ? AND destination IS NULL AND `+finishedStatuses+`
		 ORDER BY id DESC LIMIT 1`,
		kind, volumeID)
	return scanRun(row.Scan)
}

// LatestFinishedFullIndex returns the most recent terminal-status index run of
// the volume that read every file, or sql.ErrNoRows.
func (s *Store) LatestFinishedFullIndex(ctx context.Context, volumeID int64) (Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+`
		 FROM runs
		 WHERE kind = 'index' AND volume_id = ? AND shallow = 0 AND `+finishedStatuses+`
		 ORDER BY id DESC LIMIT 1`,
		volumeID)
	return scanRun(row.Scan)
}

// LatestFinishedPush returns the most recent terminal-status push this node
// made of the volume to destination, a target of kind to, or sql.ErrNoRows.
func (s *Store) LatestFinishedPush(ctx context.Context, volumeID int64, destination string, to PushKind) (Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+`
		 FROM runs
		 WHERE kind = 'sync' AND volume_id = ? AND destination = ?
		   AND `+finishedStatuses+` AND `+to.runFilter()+`
		 ORDER BY id DESC LIMIT 1`,
		volumeID, destination)
	return scanRun(row.Scan)
}

// UnfinishedPushes returns the pushes this node made of the volume to
// destination, a target of kind to, that are later than the run afterRunID and
// read running or aborted.
func (s *Store) UnfinishedPushes(ctx context.Context, volumeID int64, destination string, to PushKind, afterRunID int64) ([]Run, error) {
	return queryRows(ctx, s.db,
		`SELECT `+runColumns+` FROM runs
		 WHERE kind = 'sync' AND volume_id = ? AND destination = ? AND id > ?
		   AND status IN ('running','aborted') AND `+to.runFilter(),
		scanRunRow, volumeID, destination, afterRunID)
}

// LatestSuccessfulSyncRun returns the most recent push this node made of
// the volume to destination, a target of kind to, that finished in status
// 'success'. The packed push uses it as the destination's manifest watermark:
// a success means that run's objects and segment were confirmed landed, so the
// next delta starts after it; failed and partial runs left no segment and must
// stay covered by the next delta.
// Returns sql.ErrNoRows when the destination has no successful sync of
// the volume yet.
func (s *Store) LatestSuccessfulSyncRun(ctx context.Context, volumeID int64, destination string, to PushKind) (Run, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+runColumns+`
		FROM runs
		WHERE kind = 'sync' AND volume_id = ? AND destination = ?
		  AND status = 'success' AND `+to.runFilter()+`
		ORDER BY id DESC LIMIT 1
	`, volumeID, destination)
	return scanRun(row.Scan)
}

// FirstSyncEndedAfter returns when, in nanoseconds, the volume's first
// successful sync to the destination later than the run afterRunID ended, or
// sql.ErrNoRows.
func (s *Store) FirstSyncEndedAfter(ctx context.Context, volumeID int64, destination string, afterRunID int64) (int64, error) {
	var endedAtNs int64
	err := s.db.QueryRowContext(ctx, `
		SELECT ended_at_ns FROM runs
		WHERE kind = 'sync' AND status = 'success'
		  AND volume_id = ? AND destination = ? AND id > ? AND `+PushToDestination.runFilter()+`
		ORDER BY id LIMIT 1
	`, volumeID, destination, afterRunID).Scan(&endedAtNs)
	return endedAtNs, err
}

// LastSuccessfulWholeVolumePushRunID returns the highest local run id of
// a successful whole-volume push this node made of the volume to
// destination, a target of kind to, or 0 when the destination has no such
// push yet. Every curated push (mirror, packed, and the peer handshake)
// records a kind='sync' run whose status reaches 'success' only on a fully
// landed, verified transfer of the volume's present set, so the max successful
// sync id is the freshness watermark in local run space: a path that
// became present after this run has not been pushed to destination since
// it last changed. The offload gate requires this watermark to be at or
// beyond a gated path's files.status_changed_run_id before it deletes
// the local copy.
func (s *Store) LastSuccessfulWholeVolumePushRunID(ctx context.Context, volumeID int64, destination string, to PushKind) (int64, error) {
	var id sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT MAX(id) FROM runs
		WHERE kind = 'sync' AND status = 'success'
		  AND volume_id = ? AND destination = ? AND `+to.runFilter()+`
	`, volumeID, destination).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("last successful whole-volume push to %q: %w", destination, err)
	}
	return id.Int64, nil
}

// PushedBetween reports whether a successful whole-volume push of the volume to
// destination, a target of kind to, started after run appeared had ended, with
// an id above since and below before.
func (s *Store) PushedBetween(ctx context.Context, volumeID int64, destination string, to PushKind, appeared, since, before int64) (bool, error) {
	var pushed bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM runs
			WHERE kind = 'sync' AND status = 'success' AND volume_id = ? AND destination = ? AND `+to.runFilter()+`
			  AND id > ? AND id < ? AND started_at_ns > (SELECT ended_at_ns FROM runs WHERE id = ?))
	`, volumeID, destination, max(appeared, since), before, appeared).Scan(&pushed)
	return pushed, err
}

// ListInboundRuns returns the ids of the runs in which peer pushed files of the
// volume to this node.
func (s *Store) ListInboundRuns(ctx context.Context, volumeID int64, peer string) (map[int64]bool, error) {
	ids, err := queryRows(ctx, s.db, `
		SELECT id FROM runs
		WHERE volume_id = ? AND destination = ? AND kind = 'sync'
		  AND peer_node_id IS NOT NULL AND shallow IS NULL
	`, scanID, volumeID, peer)
	if err != nil {
		return nil, fmt.Errorf("list the pushes of %q to this node: %w", peer, err)
	}
	inbound := make(map[int64]bool, len(ids))
	for _, id := range ids {
		inbound[id] = true
	}
	return inbound, nil
}

// LatestSuccessfulRunsByVolumeAndKind returns the most recent success or
// partial run for each (volume_id, kind) pair in one SQL pass, as a
// nested map keyed first by volume id and then by run kind. Used by the
// TUI's Dashboard and Volumes screens to compute "last index" / "last
// sync" without scanning a bounded recent-runs window — that approach
// silently returned "—" for volumes whose last successful run had fallen
// out of the window on long-lived installs.
//
// Runs with NULL volume_id (today's cross-volume sync placeholder) are
// excluded; cross-volume runs don't belong to any single volume row.
// Sync runs are de-duplicated across destinations: a volume's "last sync"
// is this node's latest successful push to any of its targets (see
// ownPushFilter).
func (s *Store) LatestSuccessfulRunsByVolumeAndKind(ctx context.Context) (map[int64]map[string]Run, error) {
	// Correlated subquery picks the max id per (volume_id, kind) among
	// success/partial rows. SQLite handles the NULL semantics correctly:
	// rows with NULL volume_id never match the correlation predicate, so
	// they are excluded from the outer result without an extra clause.
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+runColumns+`
		FROM runs r1
		WHERE r1.status IN ('success','partial')
		  AND r1.volume_id IS NOT NULL
		  AND r1.id = (
		    SELECT MAX(r2.id) FROM runs r2
		    WHERE r2.volume_id = r1.volume_id
		      AND r2.kind = r1.kind
		      AND r2.status IN ('success','partial')
		      AND (r2.kind <> ? OR `+ownPushFilter+`)
		  )
	`, RunKindSync)
	if err != nil {
		return nil, fmt.Errorf("latest successful runs: %w", err)
	}
	defer rows.Close()
	out := map[int64]map[string]Run{}
	for rows.Next() {
		r, err := scanRun(rows.Scan)
		if err != nil {
			return nil, err
		}
		if !r.VolumeID.Valid {
			continue
		}
		byKind, ok := out[r.VolumeID.Int64]
		if !ok {
			byKind = map[string]Run{}
			out[r.VolumeID.Int64] = byKind
		}
		byKind[r.Kind] = r
	}
	return out, rows.Err()
}

// HasRunningRun reports whether any 'running' run of the given kind
// exists for (volumeID, destination). destination "" matches the
// SQL NULL column (the schema constraint for index/audit kinds); a
// non-empty destination is matched exactly.
//
// The scheduler calls this before kicking a new run so a stale
// 'running' row (from a crashed prior run, cleared via `runs fail`)
// or a concurrent CLI invocation produces a clean skip log rather
// than racing into a duplicate. Implemented via SELECT EXISTS so
// SQLite short-circuits at the first match rather than walking every
// matching row (COUNT(*) semantics).
func (s *Store) HasRunningRun(ctx context.Context, kind string, volumeID int64, destination string) (bool, error) {
	var found bool
	var err error
	if destination == "" {
		err = s.db.QueryRowContext(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM runs
			   WHERE kind = ? AND volume_id = ? AND destination IS NULL
			     AND status = 'running'
			 )`,
			kind, volumeID).Scan(&found)
	} else {
		err = s.db.QueryRowContext(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM runs
			   WHERE kind = ? AND volume_id = ? AND destination = ?
			     AND status = 'running'
			 )`,
			kind, volumeID, destination).Scan(&found)
	}
	if err != nil {
		return false, fmt.Errorf("check running run: %w", err)
	}
	return found, nil
}

// ReapedRuns is what AbortRunningRuns did with the runs it found running,
// each list oldest first.
type ReapedRuns struct {
	Aborted []int64
	// Offloading are left running: the process of each offload still works.
	Offloading []int64
}

// AbortRunningRuns transitions every run currently in 'running' to
// 'aborted', stamping ended_at_ns, recording reason as the row's error,
// and appending an 'abort' runs_audit transition per reaped row so the
// append-only trail records who moved the row and why. The run of an offload
// whose process still works stays running (see StillOffloading). It returns
// the ids reaped and those left, so the caller can log them.
//
// Called once at agent startup to clear phantom 'running' rows left by a
// prior agent that was killed mid-run (#157, F14): those rows otherwise
// block BeginSyncRunIfClear/BeginIndexRunIfClear forever and render as a
// live, elapsed-ticking banner in the TUI hours later. A freshly started
// agent has kicked nothing yet, so at startup every other 'running' row
// necessarily predates it — the reap assumes the agent is the single
// writer of runs on this node (the reference-setup model), and a
// concurrent CLI run started against the same DB is out of scope.
func (s *Store) AbortRunningRuns(ctx context.Context, reason string) (ReapedRuns, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReapedRuns{}, fmt.Errorf("begin abort running runs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	running, err := runningRunsTx(ctx, tx)
	if err != nil {
		return ReapedRuns{}, err
	}
	var reaped ReapedRuns
	atNs := NowNs()
	for _, r := range running {
		works, err := s.StillOffloading(r)
		if err != nil {
			return ReapedRuns{}, err
		}
		if works {
			reaped.Offloading = append(reaped.Offloading, r.ID)
			continue
		}
		if err := abortRunTx(ctx, tx, r.ID, reason, atNs); err != nil {
			return ReapedRuns{}, err
		}
		reaped.Aborted = append(reaped.Aborted, r.ID)
	}
	if err := tx.Commit(); err != nil {
		return ReapedRuns{}, fmt.Errorf("commit abort running runs: %w", err)
	}
	return reaped, nil
}

func abortRunTx(ctx context.Context, tx *sql.Tx, id int64, reason string, atNs int64) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs SET ended_at_ns = ?, status = ?, error = ?
		WHERE id = ? AND status = 'running'
	`, atNs, RunStatusAborted, reason, id); err != nil {
		return fmt.Errorf("abort run %d: %w", id, err)
	}
	return appendRunAuditTx(ctx, tx, RunAuditEntry{RunID: id, Transition: TransitionAbort, Note: reason}, atNs)
}

// runningRunsTx returns every 'running' run inside tx, oldest first, so the
// reap order and the returned lists are deterministic.
func runningRunsTx(ctx context.Context, tx *sql.Tx) ([]Run, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+runColumns+` FROM runs WHERE status = 'running' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list running runs: %w", err)
	}
	defer rows.Close()
	var runs []Run
	for rows.Next() {
		r, err := scanRunRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan running run: %w", err)
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}
