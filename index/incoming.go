package index

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mbertschler/squirrel/store"
)

// StagingDirName is the reserved directory at the root of a volume that holds
// files on their way in.
const StagingDirName = ".squirrel-staging"

const incomingPrefix = "incoming-"

// IncomingDir is the directory of the volume at root in which peer-sync run
// runID keeps the temporary files of what it receives.
func IncomingDir(root string, runID int64) string {
	return filepath.Join(root, StagingDirName, incomingPrefix+strconv.FormatInt(runID, 10))
}

// IncomingRunID returns the run whose IncomingDir is named name. ok is false for
// any other name.
func IncomingRunID(name string) (runID int64, ok bool) {
	digits, found := strings.CutPrefix(name, incomingPrefix)
	id, err := strconv.ParseUint(digits, 10, 63)
	return int64(id), found && err == nil
}

// ReceivedRun returns the run whose IncomingDir path is, when the index knows it
// as a peer-sync run that received into the volume. ok is false for every other
// path.
func ReceivedRun(ctx context.Context, s *store.Store, volumeID int64, root, path string) (run store.Run, ok bool, err error) {
	runID, named := IncomingRunID(filepath.Base(path))
	if !named || path != IncomingDir(root, runID) {
		return store.Run{}, false, nil
	}
	run, err = s.GetRun(ctx, runID)
	if store.IsNotFound(err) {
		return store.Run{}, false, nil
	}
	if err != nil {
		return store.Run{}, false, err
	}
	received := run.Kind == store.RunKindSync && run.VolumeID.Int64 == volumeID &&
		run.PeerNodeID.Valid && !run.Shallow.Valid
	return run, received, nil
}
