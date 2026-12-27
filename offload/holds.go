package offload

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// LastPush is this machine's last successful whole-volume push to a target.
type LastPush struct {
	// Run is its run, zero where there is none.
	Run     int64
	unended map[int64]bool
}

// LoadLastPush reads the last push of the volume to target, a target of kind to.
func LoadLastPush(ctx context.Context, s *store.Store, volumeID int64, target string, to store.PushKind) (LastPush, error) {
	run, err := s.LastSuccessfulWholeVolumePushRunID(ctx, volumeID, target, to)
	if err != nil {
		return LastPush{}, fmt.Errorf("load last push watermark for %q: %w", target, err)
	}
	unended, err := s.ListRunsUnendedAtStart(ctx, volumeID, run)
	if err != nil {
		return LastPush{}, fmt.Errorf("load runs unended at the last push to %q: %w", target, err)
	}
	return LastPush{Run: run, unended: unended}, nil
}

// predates reports that the push ran before the run that brought the row's file
// here.
func (p LastPush) predates(row store.FileRow) bool { return p.Run < becamePresentRunID(row) }

// overlapped reports that that run had not ended when the push started. A run
// commits its files any time before it ends, so the push can have listed what to
// send without this one.
func (p LastPush) overlapped(row store.FileRow) bool { return p.unended[becamePresentRunID(row)] }

// Coverage is what this machine's records say a place covers.
type Coverage struct {
	// Runs is the highest run covered per origin node.
	Runs map[int64]int64
	// Push, when set, is the last push to a place this machine pushes to, which
	// has to have carried the file.
	Push *LastPush
	// Sent are the runs in which the place pushed files here.
	Sent map[int64]bool
}

// Holds reports whether the place has the row's content, of origin node at run:
// it sent it here, or the recorded coverage reaches it.
func (c Coverage) Holds(node, run int64, row store.FileRow) bool {
	if c.Sent[row.FirstSeenRunID] || c.Sent[becamePresentRunID(row)] {
		return true
	}
	return c.Runs[node] >= run && (c.Push == nil || !c.Push.predates(row) && !c.Push.overlapped(row))
}

// HoldsFreed is Holds for a freed file. Its row says when it was freed, so the
// last push has to have run after the file first appeared here.
func (c Coverage) HoldsFreed(node, run int64, row store.FileRow) bool {
	row.StatusChangedRunID = sql.NullInt64{}
	return c.Holds(node, run, row)
}
