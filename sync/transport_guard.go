package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/mbertschler/squirrel/volmark"
)

// errGuardRefused marks a move or removal the name guard does not permit.
var errGuardRefused = errors.New("the name guard refuses this operation")

// nameGuard is the only gate on what may move or disappear on a
// destination. Layouts never hold the raw transport: they get a
// guardedTransport, whose Rename and Remove pass through permit first.
type nameGuard struct {
	volumeDir string // the volume's directory under the destination root
	runID     int64  // the push holding the guard
	// content marks a packed push, whose commits land
	// on artifact names (see artifact); displacement is a mirror's alone.
	content bool
	// bootstrap lets a push under --init write the volume marker and the
	// root marker, before it holds a run.
	bootstrap bool
	// finished reports whether a run has ended, so its staging may go.
	finished func(runID int64) bool
	// history holds the names in the folder's own history that a mirror push
	// writes, and the folders between each and its run's.
	history map[string]bool
}

type guardOp int

const (
	opRemove guardOp = iota
	opRename
)

// permit is the whole audit surface for destroying or moving bytes on a
// destination. A bootstrap guard allows, run or not:
//
//   - Remove of the staged volume marker,
//     <volume>/.squirrel-staging/volume-marker, and its Rename onto
//     <volume>/.squirrel-volume;
//   - Remove of the staged root marker,
//     <volume>/.squirrel-staging/root-marker, and its Rename onto
//     .squirrel-naming.
//
// Every guard allows Remove of a view probe, the random bytes a verify pass
// wrote to learn what the server's commands see:
// <volume>/.squirrel-staging/view-probe-<hex>.
//
// Beyond that, a guard held by no run (runID 0, a dry run's reads)
// refuses everything; otherwise it allows:
//
//   - Remove of a staging entry, or an emptied staging run directory,
//     of a run that has finished: <volume>/.squirrel-staging/run-<id>[/<key>];
//   - Remove of a ride-along snapshot: <volume>/.squirrel-index/index-*.db;
//   - for a mirror, Remove of the name probe,
//     <volume>/.squirrel-staging/fold-probe-é;
//   - Rename from this run's staging onto a snapshot name (the ride-along),
//     or onto what the layout commits: a live name for a mirror, an
//     artifact name for the packed layout (see artifact);
//   - for a mirror, Rename of a live name to the same path under this
//     run's history (a displacement):
//     <volume>/.squirrel-history/run-<this run>/<path>.
//
// A mirror's live names are those of the folder, and those in the folder's own
// history that this push writes (see history).
//
// Every Rename lands on a name that does not exist yet: the transport
// fails one onto an existing name.
func (g nameGuard) permit(op guardOp, name, to string) error {
	switch {
	case g.bootstrap && name == markerStagingName(g.volumeDir) && (op == opRemove || to == path.Join(g.volumeDir, volmark.MarkerName)):
		return nil
	case g.bootstrap && name == rootMarkerStagingName(g.volumeDir) && (op == opRemove || to == rootMarkerName):
		return nil
	case op == opRemove && isViewProbe(name):
		return nil
	case g.runID == 0:
	case op == opRemove:
		if g.removable(name) {
			return nil
		}
	case op == opRename:
		if rel, ok := g.liveRel(name); ok && !g.content && to == historyName(g.volumeDir, g.runID, rel) {
			return nil
		}
		if g.stagedByThisRun(name) && (g.snapshot(to) || g.commitTarget(to)) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s %q → %q", errGuardRefused, [...]string{"remove", "rename"}[op], name, to)
}

// commitTarget reports whether a staged file may be committed onto name.
func (g nameGuard) commitTarget(name string) bool {
	if g.content {
		return g.artifact(name)
	}
	_, ok := g.liveRel(name)
	return ok
}

// artifact reports whether name is one a packed push commits: a
// content object, objects/<hex>; a pack, packs/<hex>; this run's placement
// map, packs/map-<run>; or this run's manifest segment,
// <volume>/index/run-<run>.
func (g nameGuard) artifact(name string) bool {
	dir, base := path.Split(name)
	run := strconv.FormatInt(g.runID, 10)
	switch dir {
	case ObjectsDirName + "/":
		return isStagingKey(base)
	case PacksDirName + "/":
		return isStagingKey(base) || base == packMapPrefix+run
	case g.volumeDir + "/" + ManifestDirName + "/":
		return base == "run-"+run
	}
	return false
}

// snapshot reports whether name is a ride-along snapshot of the volume:
// <volume>/.squirrel-index/index-*.db.
func (g nameGuard) snapshot(name string) bool {
	rel, ok := strings.CutPrefix(name, g.volumeDir+"/"+IndexDirName+"/")
	return ok && !strings.Contains(rel, "/") && isSnapshotName(rel)
}

func (g nameGuard) removable(name string) bool {
	if g.snapshot(name) || (!g.content && name == foldProbeName(g.volumeDir)) {
		return true
	}
	runID, key, ok := g.stagingParts(name)
	if !ok || runID == g.runID || !g.finished(runID) {
		return false
	}
	return key == "" || isStagingKey(key)
}

func (g nameGuard) stagedByThisRun(name string) bool {
	runID, key, ok := g.stagingParts(name)
	return ok && runID == g.runID && isStagingKey(key)
}

// stagingParts splits <volume>/.squirrel-staging/run-<id>[/<key>].
func (g nameGuard) stagingParts(name string) (runID int64, key string, ok bool) {
	rest, found := strings.CutPrefix(name, g.volumeDir+"/"+StagingDirName+"/run-")
	if !found {
		return 0, "", false
	}
	idText, key, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText || strings.Contains(key, "/") {
		return 0, "", false
	}
	return id, key, true
}

// liveRel returns the volume-relative path of a name in the mirrored tree:
// inside the volume directory, not the volume marker, and outside every
// reserved directory, or one of history.
func (g nameGuard) liveRel(name string) (string, bool) {
	rel, found := strings.CutPrefix(name, g.volumeDir+"/")
	if !found || !fs.ValidPath(rel) || rel == "." || rel == volmark.MarkerName {
		return "", false
	}
	top, _, _ := strings.Cut(rel, "/")
	if isReservedFolderPath(top) && !g.history[rel] {
		return "", false
	}
	return rel, true
}

// viewProbePrefix starts the name of a view probe.
const viewProbePrefix = "view-probe-"

// viewProbeName is where a verify pass writes the view probe key, a random
// 64-character hex string: <volume>/.squirrel-staging/view-probe-<key>.
func viewProbeName(volumeDir, key string) string {
	return path.Join(volumeDir, StagingDirName, viewProbePrefix+key)
}

func isViewProbe(name string) bool {
	dir, base := path.Split(name)
	key, ok := strings.CutPrefix(base, viewProbePrefix)
	return ok && isStagingKey(key) && path.Base(dir) == StagingDirName
}

// historyName is where a displacement by runID moves the volume-relative
// path rel: <volume>/.squirrel-history/run-<runID>/<rel>.
func historyName(volumeDir string, runID int64, rel string) string {
	return path.Join(volumeDir, HistoryDirName, "run-"+strconv.FormatInt(runID, 10), rel)
}

// markerStagingBase is the staging name the volume marker is written to
// before it is renamed onto .squirrel-volume.
const markerStagingBase = "volume-marker"

// markerStagingName is where a --init push stages the volume marker:
// <volume>/.squirrel-staging/volume-marker.
func markerStagingName(volumeDir string) string {
	return path.Join(volumeDir, StagingDirName, markerStagingBase)
}

// rootMarkerStagingBase is the staging name the root marker is written to
// before it is renamed onto .squirrel-naming.
const rootMarkerStagingBase = "root-marker"

// rootMarkerStagingName is where a --init push stages the root marker:
// <volume>/.squirrel-staging/root-marker.
func rootMarkerStagingName(volumeDir string) string {
	return path.Join(volumeDir, StagingDirName, rootMarkerStagingBase)
}

// stagingName is where runID stages the path whose key is key:
// <volume>/.squirrel-staging/run-<runID>/<key>.
func stagingName(volumeDir string, runID int64, key string) string {
	return path.Join(volumeDir, StagingDirName, "run-"+strconv.FormatInt(runID, 10), key)
}

// isStagingKey reports whether key is the staging name of one path: the
// lowercase hex BLAKE3 of the volume-relative path, so it stays unique on a
// destination that folds case.
func isStagingKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, c := range key {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// guardedTransport is the transport a layout holds: every Rename and
// Remove passes the name guard first.
type guardedTransport struct {
	transport
	guard nameGuard
}

func (t guardedTransport) Rename(ctx context.Context, from, to string) error {
	if err := t.guard.permit(opRename, from, to); err != nil {
		return err
	}
	return t.transport.Rename(ctx, from, to)
}

func (t guardedTransport) Remove(ctx context.Context, name string) error {
	if err := t.guard.permit(opRemove, name, ""); err != nil {
		return err
	}
	return t.transport.Remove(ctx, name)
}
