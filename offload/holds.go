package offload

import (
	"context"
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
	// Lost is true for the contents whose every copy at the place is lost.
	Lost map[int64]bool
	// pushed has, per stay, whether a push to the place ran during it, and
	// freedLost the freed files that the place, a machine, is recorded to have
	// lost.
	pushed    map[stay]bool
	freedLost map[store.FreedKey]bool
}

// stay is the time a freed file was in the folder: from the run it first
// appeared in to the run that freed it.
type stay struct{ appeared, freed int64 }

func stayOf(row store.FileRow) stay { return stay{row.FirstSeenRunID, row.StatusChangedRunID.Int64} }

// Holds reports whether the place has the row's content, of origin node at run:
// it sent it here, or the recorded coverage reaches it and its copy isn't lost.
func (c Coverage) Holds(node, run int64, row store.FileRow) bool {
	if c.Sent[row.FirstSeenRunID] || c.Sent[becamePresentRunID(row)] {
		return true
	}
	return !c.Lost[row.ContentID] && c.Runs[node] >= run && (c.Push == nil || !c.Push.predates(row) && !c.Push.overlapped(row))
}

// HoldsFreed is Holds for a freed file: beside the coverage, a push to the place
// has to have run while the file was in the folder, and no check since found the
// file lost there. LoadPushed reads both.
func (c Coverage) HoldsFreed(node, run int64, row store.FileRow) bool {
	return !c.lostFreed(row) && (c.Sent[row.FirstSeenRunID] || c.Runs[node] >= run && c.pushed[stayOf(row)])
}

func (c Coverage) lostFreed(row store.FileRow) bool {
	return c.freedLost[store.FreedKey{Path: row.Path, ContentID: row.ContentID}]
}

// LoadPushed reads, for each of the freed rows, whether a push to target ran
// during its stay, since the last reset of target, and for a machine which of
// them it lost.
func (c *Coverage) LoadPushed(ctx context.Context, s *store.Store, volumeID int64, target string, to store.PushKind, freed []store.FileRow) error {
	reset, err := s.LatestDestinationResetRunID(ctx, target)
	if err != nil {
		return err
	}
	if to == store.PushToPeer {
		if c.freedLost, err = s.ListFreedLossKeys(ctx, volumeID, target); err != nil {
			return err
		}
	}
	c.pushed = map[stay]bool{}
	for _, row := range freed {
		key := stayOf(row)
		if _, read := c.pushed[key]; read {
			continue
		}
		if c.pushed[key], err = s.PushedBetween(ctx, volumeID, target, to, key.appeared, reset, key.freed); err != nil {
			return fmt.Errorf("look for a push of freed files to %q: %w", target, err)
		}
	}
	return nil
}
