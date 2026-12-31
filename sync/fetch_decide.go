package sync

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/store"
)

// fetchAction is what a fetch does with one file of the machine's list.
type fetchAction int

const (
	// fetchNothing leaves the file to the push, which decides.
	fetchNothing fetchAction = iota
	// fetchAgreed records that both machines last had the file.
	fetchAgreed
	// fetchNew brings a file to a path where this machine has none.
	fetchNew
	// fetchLater brings the version which came after the one this machine has.
	fetchLater
)

// decide compares file with this index, and returns the row of the version here
// as well, which is zero where there is none.
func (f *nodeFetch) decide(file peerFile) (fetchAction, store.FileRow, error) {
	rows, err := f.store.ListHistoryByPath(f.ctx, f.volID, file.rel)
	if err != nil {
		return fetchNothing, store.FileRow{}, fmt.Errorf("look up %s: %w", file.rel, err)
	}
	live := slices.IndexFunc(rows, func(row store.FileRow) bool { return row.Status != store.StatusSuperseded })
	agreed, err := f.agreedOn(file.rel)
	if err != nil {
		return fetchNothing, store.FileRow{}, err
	}
	if live < 0 {
		what, err := f.decideDeleted(file, rows, agreed)
		return what, store.FileRow{}, err
	}
	here := rows[live]
	if agreed.Blake3 == nil {
		wanted, err := f.store.GivenUpByRestore(f.ctx, here)
		if err != nil || wanted {
			return fetchNew, here, err
		}
	}
	if here.Status == store.StatusMissing && agreed.Blake3 != nil {
		back, err := f.comesBack(file.rel, agreed.Blake3)
		if err != nil || back {
			return fetchNew, here, err
		}
	}
	return decideListed(here, rows, agreed, file), here, nil
}

// comesBack reports whether an agreed file which is gone from here is fetched
// again: on a keeper, and in an archive unless another path has its content, as
// after a rename.
func (f *nodeFetch) comesBack(rel string, agreed []byte) (bool, error) {
	if f.keeper {
		return true, nil
	}
	if !f.mode.Archived(rel) {
		return false, nil
	}
	moved, err := f.store.HasPresentContent(f.ctx, f.volID, agreed)
	return !moved, err
}

// decideDeleted decides for a path without a file here. Where one was deleted, the
// machine's comes back only as a later version, or as one put back after it heard of
// the deletion. fetchAgreed makes it hear of the deletion.
func (f *nodeFetch) decideDeleted(file peerFile, earlier []store.FileRow, agreed store.Agreement) (fetchAction, error) {
	deleted, err := f.store.GetDeleted(f.ctx, f.volID, file.rel)
	if err != nil || deleted == nil || agreed.Deleted {
		return fetchNew, err
	}
	known := bytes.Equal(file.digest, agreed.Blake3)
	if agreed.Blake3 == nil {
		known = bytes.Equal(file.digest, deleted) ||
			slices.ContainsFunc(earlier, func(row store.FileRow) bool { return bytes.Equal(row.Blake3, file.digest) })
	}
	if known {
		return fetchAgreed, nil
	}
	return fetchNew, nil
}

// decideListed decides for a path at which this index has the file here. earlier
// are all versions it had there. A file that is gone here comes back only as an
// edit, or, if nothing was agreed, in a content which it never had here. Other bytes
// under the size and time of this machine's are damage. A file put back at a path that
// was deleted has nothing in common with the machine's. One whose deletion the machine
// was told of stays told, until it answers.
func decideListed(here store.FileRow, earlier []store.FileRow, agreement store.Agreement, file peerFile) fetchAction {
	state := deletions.StateOf(here.Status, agreement, false)
	missing := here.Status == store.StatusMissing
	agreed := agreement.Blake3
	if state == deletions.PutBack {
		agreed = nil
	}
	unchanged := bytes.Equal(agreed, here.Blake3)
	switch {
	case bytes.Equal(here.Blake3, file.digest):
		if missing && state != deletions.Untold {
			return fetchNothing
		}
		return fetchAgreed
	case here.Status == store.StatusOffloaded:
		return fetchNothing
	case agreed == nil:
		if missing && !slices.ContainsFunc(earlier, func(row store.FileRow) bool { return bytes.Equal(row.Blake3, file.digest) }) {
			return fetchNew
		}
		return fetchNothing
	case missing && !bytes.Equal(agreed, file.digest):
		return fetchNew
	case here.DamagedInto(file.digest, file.size, file.mtimeNs):
		return fetchNothing
	case !missing && unchanged:
		return fetchLater
	case !missing && replacedLater(earlier, agreed, file.digest):
		return fetchAgreed
	}
	return fetchNothing
}

// replacedLater reports whether this machine had later at the path after agreed,
// and edited it since.
func replacedLater(rows []store.FileRow, agreed, later []byte) bool {
	replaced := func(digest []byte) int64 {
		i := slices.IndexFunc(rows, func(row store.FileRow) bool {
			return row.Status == store.StatusSuperseded && bytes.Equal(row.Blake3, digest)
		})
		if i < 0 {
			return 0
		}
		return rows[i].StatusChangedRunID.Int64
	}
	at := replaced(agreed)
	return at > 0 && at < replaced(later)
}
