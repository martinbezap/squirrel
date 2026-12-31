package deletions

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// Deletions wait for a person where there are more than manyFiles of them and more
// than one in partOfAll of the files both machines have, or more than manyFiles
// below a folder with nothing left in it, as the mount point of a disk that is away.
const (
	manyFiles = 20
	partOfAll = 10
)

// Found is what a machine would tell a peer about the files deleted on it.
type Found struct {
	// Ready are the deletions to send, and Waiting those that a person has to
	// confirm first. Why says what makes them wait.
	Ready   []store.GoneFile
	Waiting []store.GoneFile
	Why     string
}

// Sentence says that n deletions of the volume wait, why, and what to do.
func Sentence(volume string, n int, why string) string {
	return fmt.Sprintf("%d file(s) are gone from this machine and wait to be deleted elsewhere (%s): put them back, "+
		"or run `squirrel sync %s --confirm-deletions`", n, why, volume)
}

// Find looks for the files of the volume in root which this machine and the peer
// both had and whose deletion travels: those which were deleted here and are
// mutable by mode, the peer's mode of the volume, or which were moved. A machine
// that others sync to finds none: a file which leaves it is lost. A folder with an
// unfinished restore has none. With confirmed, none of them waits.
func Find(ctx context.Context, s *store.Store, root string, peer store.Peer, mode pathselect.Mode, confirmed bool) (Found, error) {
	receives, err := s.ReceivesSyncs(ctx, peer.VolumeID)
	if err != nil || receives {
		return Found{}, err
	}
	if from, err := volmark.UnfinishedRestore(root); err != nil || from != "" {
		return Found{}, err
	}
	gone, err := s.ListGone(ctx, peer)
	gone = slices.DeleteFunc(gone, func(g store.GoneFile) bool { return !g.Moved && !mode.Mutable(g.Path) })
	if err != nil || len(gone) == 0 {
		return Found{}, err
	}
	deleted, emptied, err := onDisk(ctx, s, root, peer, gone)
	if err != nil {
		return Found{}, err
	}
	if confirmed {
		return Found{Ready: deleted}, nil
	}
	agreed, err := s.CountAgreed(ctx, peer)
	if err != nil {
		return Found{}, err
	}
	return hold(deleted, emptied, agreed), nil
}

// onDisk keeps the files that were deleted, and names the emptied folder above each
// that lies below one. A file of which the disk tells nothing isn't deleted.
func onDisk(ctx context.Context, s *store.Store, root string, peer store.Peer, gone []store.GoneFile) (deleted []store.GoneFile, emptied map[string]string, err error) {
	disk := NewDisk(root)
	emptied = map[string]string{}
	for _, file := range gone {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		at, err := disk.At(file.Path)
		if err != nil || at.Blocked {
			continue
		}
		if at.Exists {
			isFolder, err := listedFolder(ctx, s, peer.VolumeID, file.Path, at)
			if err != nil {
				return nil, nil, err
			}
			if !isFolder {
				continue
			}
		}
		if at.Empty {
			emptied[file.Path] = at.Above
		}
		deleted = append(deleted, file)
	}
	return deleted, emptied, nil
}

// listedFolder reports whether the file at rel gave its name to a folder with files
// which the index lists.
func listedFolder(ctx context.Context, s *store.Store, volumeID int64, rel string, at Place) (bool, error) {
	if !at.Type.IsDir() {
		return false, nil
	}
	below, err := s.ListPresentBelow(ctx, volumeID, rel)
	return len(below) > 0, err
}

// hold divides the deletions into those to send and those that wait. One that was sent
// before, without an answer, waits no second time. agreed is how many files both
// machines have, those that are gone from here included, except those sent before.
func hold(deleted []store.GoneFile, emptied map[string]string, agreed int) Found {
	lost := 0
	below := map[string]int{}
	for _, file := range deleted {
		if file.Moved || file.Sent {
			continue
		}
		lost++
		if folder, ok := emptied[file.Path]; ok {
			below[folder]++
		}
	}
	tooMany := lost > manyFiles && lost > agreed/partOfAll
	var found Found
	for _, file := range deleted {
		folder, ok := emptied[file.Path]
		if file.Sent || !tooMany && (!ok || below[folder] <= manyFiles) {
			found.Ready = append(found.Ready, file)
			continue
		}
		found.Waiting = append(found.Waiting, file)
		if tooMany {
			found.Why = fmt.Sprintf("that is more than one in %d files", partOfAll)
			continue
		}
		found.Why = "their folder is empty now, as when a disk isn't connected"
		if folder != "" {
			found.Why = fmt.Sprintf("the folder %q is empty now, as when a disk isn't connected", folder)
		}
	}
	return found
}

// BeginRun records the run under which a command takes files of the volume away,
// once no other run works on it. verb names the command in a refusal.
func BeginRun(ctx context.Context, s *store.Store, volume store.Volume, verb string) (int64, error) {
	runID, blocker, err := s.BeginDeleteRunIfClear(ctx, volume.ID)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", verb, volume.Name, err)
	}
	if blocker != nil {
		return 0, fmt.Errorf("%s %s refused: %s run %d is already running (started %s); wait until it has ended, or end its process, then run the command again",
			verb, volume.Name, blocker.Kind, blocker.ID, time.Unix(0, blocker.StartedAtNs).UTC().Format(time.RFC3339))
	}
	return runID, nil
}
