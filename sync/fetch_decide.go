package sync

import (
	"bytes"
	"fmt"
	"slices"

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
	if live < 0 {
		return fetchNew, store.FileRow{}, nil
	}
	agreed, err := f.store.GetAgreed(f.ctx, f.peer(), file.rel)
	return decideListed(rows[live], rows, agreed, file), rows[live], err
}

// decideListed decides for a path at which this index has the file here. earlier
// are all versions it had there. A file that is gone here comes back only as an
// edit, or, if nothing was agreed, in a content which it never had here. Other
// bytes under the size and time of this machine's are damage.
func decideListed(here store.FileRow, earlier []store.FileRow, agreed []byte, file peerFile) fetchAction {
	missing := here.Status == store.StatusMissing
	unchanged := bytes.Equal(agreed, here.Blake3)
	switch {
	case bytes.Equal(here.Blake3, file.digest):
		if missing && agreed == nil {
			return fetchNothing
		}
		return fetchAgreed
	case here.DamagedInto(file.digest, file.size, file.mtimeNs) || here.Status == store.StatusOffloaded:
		return fetchNothing
	case agreed == nil:
		if missing && !slices.ContainsFunc(earlier, func(row store.FileRow) bool { return bytes.Equal(row.Blake3, file.digest) }) {
			return fetchNew
		}
		return fetchNothing
	case missing && !bytes.Equal(agreed, file.digest):
		return fetchNew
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
