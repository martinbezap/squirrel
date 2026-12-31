package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/zeebo/blake3"
)

// The process of a running run holds the run's lock shared, from before the row
// can be seen until after the run has ended, and the operating system lets it
// go with the process. Runs of one kind, volume and destination share a lock.

// holdWait outlasts a probe, which holds a run's lock alone for a moment.
// probeWait does the same for a second probe.
const (
	holdWait  = time.Second
	probeWait = 20 * time.Millisecond
	lockRetry = 2 * time.Millisecond
)

func runLockName(r Run) string {
	subject := blake3.Sum256(fmt.Appendf(nil, "%s/%d/%s", r.Kind, r.VolumeID.Int64, r.Destination.String))
	return fmt.Sprintf("run-%x", subject[:8])
}

func (s *Store) waitLockBeside(name string, shared bool, wait time.Duration) (lock io.Closer, held bool, err error) {
	for giveUp := time.Now().Add(wait); ; time.Sleep(lockRetry) {
		lock, held, err = s.lockBeside(name, shared)
		if !held || time.Now().After(giveUp) {
			return lock, held, err
		}
	}
}

// RunAlive reports whether the process of the running run r may still work. A
// run whose lock is held, or can't be asked for, counts as alive.
func (s *Store) RunAlive(r Run) bool {
	lock, held, err := s.waitLockBeside(runLockName(r), false, probeWait)
	if held || err != nil {
		return true
	}
	_ = lock.Close()
	return false
}

func (s *Store) holdRun(r Run) error {
	lock, held, err := s.waitLockBeside(runLockName(r), true, holdWait)
	if held {
		err = errors.New("another process holds it")
	}
	if err != nil {
		return fmt.Errorf("take the lock of run %d: %w", r.ID, err)
	}
	s.runLocks.Store(r.ID, lock)
	return nil
}

func (s *Store) releaseRun(id int64) {
	if lock, ok := s.runLocks.LoadAndDelete(id); ok {
		_ = lock.(io.Closer).Close()
	}
}

func (s *Store) releaseAllRuns() {
	s.runLocks.Range(func(id, _ any) bool {
		s.releaseRun(id.(int64))
		return true
	})
}

// beginRunning is commitRunning in a transaction of its own.
func (s *Store) beginRunning(ctx context.Context, what, insert string, args ...any) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin %s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	return s.commitRunning(ctx, tx, what, insert, args...)
}

// commitRunning runs insert, which records one running run, takes that run's
// lock while the row can't be seen yet, and commits tx. Before it takes the
// lock, it ends the dead runs that share it, which would read alive with it.
func (s *Store) commitRunning(ctx context.Context, tx *sql.Tx, what, insert string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, insert, args...)
	if err != nil {
		return 0, fmt.Errorf("insert %s: %w", what, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("%s last insert id: %w", what, err)
	}
	r, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ?`, id).Scan)
	if err != nil {
		return 0, fmt.Errorf("read back %s: %w", what, err)
	}
	if _, err := s.endDeadBlockers(ctx, tx, `id <> ? AND kind = ? AND volume_id IS ? AND destination IS ?`,
		r.ID, r.Kind, r.VolumeID, r.Destination); err != nil {
		return 0, err
	}
	if err := s.holdRun(r); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		s.releaseRun(id)
		return 0, fmt.Errorf("commit %s: %w", what, err)
	}
	return id, nil
}
