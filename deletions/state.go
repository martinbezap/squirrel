package deletions

import "github.com/mbertschler/squirrel/store"

// State is what a path is between this machine and a peer.
type State int

const (
	// Unshared is a path at which the two have agreed on nothing.
	Unshared State = iota
	// Shared is a file which the two both had and which is here.
	Shared
	// Untold is a file which is gone from here, of which the peer wasn't told.
	Untold
	// Told is one of which the peer was told, without an answer so far.
	Told
	// Deleted is a path without a file, deleted as both know.
	Deleted
	// Freed is a file which was offloaded here.
	Freed
	// FreedAndDeleted is an offloaded file which was deleted elsewhere.
	FreedAndDeleted
	// PutBack is a file which is here again after a deletion that the peer knows.
	PutBack
)

// StateOf names the state of a path by the status of its live row, which is empty
// where there is none, by what is agreed with the peer, and by whether this
// machine marks the path as deleted.
func StateOf(status string, agreed store.Agreement, marked bool) State {
	switch {
	case status == store.StatusOffloaded && agreed.Deleted:
		return FreedAndDeleted
	case status == store.StatusOffloaded:
		return Freed
	case status == store.StatusPresent && agreed.Deleted:
		return PutBack
	case status == store.StatusMissing && agreed.Deleted:
		return Told
	case agreed.Deleted:
		return Deleted
	case status == "" && marked:
		return Untold
	case agreed.Blake3 == nil:
		return Unshared
	case status == store.StatusMissing:
		return Untold
	case status == store.StatusPresent:
		return Shared
	}
	return Unshared
}
