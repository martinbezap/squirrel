package agent

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"path"
	"path/filepath"
	"slices"

	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// classify answers what becomes of the sender's version of relPath.
func (r *peerSyncRouter) classify(ctx context.Context, sess *peerSession, relPath string, entry *sessionEntry) (string, error) {
	if sess.volume.Ignored.Has(relPath) {
		return syncproto.DispositionIgnored, nil
	}
	rows, err := r.srv.store.ListHistoryByPath(ctx, sess.volumeID, relPath)
	if err != nil {
		return "", err
	}
	replaced := slices.DeleteFunc(slices.Clone(rows), func(row store.FileRow) bool { return row.Status != store.StatusSuperseded })
	present := slices.IndexFunc(rows, func(row store.FileRow) bool { return row.Status == store.StatusPresent })
	entry.restores = false
	if present < 0 {
		return r.classifyAbsent(ctx, sess, relPath, entry, replaced)
	}
	live := rows[present]
	entry.priorRow, entry.archived = &live, sess.volume.Mode.Archived(relPath)
	disposition := compareVersions(live, replaced, entry)
	if disposition != syncproto.DispositionBehind || !entry.archived {
		return disposition, nil
	}
	return r.classifyArchivedOld(ctx, sess, relPath, entry, replaced)
}

// classifyArchivedOld answers for a version of an archived file which this
// machine replaced. Where this machine's disk wrote over it, it returns if the
// path has a later content which came about here, and is kept beside otherwise.
// One which moved stays out while this machine has it anywhere.
func (r *peerSyncRouter) classifyArchivedOld(ctx context.Context, sess *peerSession, relPath string, entry *sessionEntry, replaced []store.FileRow) (string, error) {
	over, err := r.srv.store.WrittenOver(ctx, sess.volumeID, relPath, entry.blake3)
	if err != nil {
		return "", err
	}
	if !over {
		copies, err := r.srv.store.ListCopies(ctx, sess.volumeID, entry.blake3)
		if err != nil || len(copies) > 0 {
			return syncproto.DispositionBehind, err
		}
		return syncproto.DispositionConflict, nil
	}
	if old, _ := findContent(replaced, entry.blake3); old.FirstSeenRunID >= entry.priorRow.FirstSeenRunID {
		return syncproto.DispositionConflict, nil
	}
	if entry.priorRow.OriginNodeID.Valid {
		first, err := r.srv.store.GetRun(ctx, entry.priorRow.FirstSeenRunID)
		if err != nil || first.Kind != store.RunKindIndex {
			return syncproto.DispositionConflict, err
		}
	}
	abs := filepath.Join(sess.volume.Path, relPath)
	if sqlitefiles.InUse(abs, abs) != nil {
		return syncproto.DispositionBehind, nil
	}
	entry.restores = true
	return syncproto.DispositionSupersede, nil
}

// compareVersions decides between live, this machine's version of a path, and the
// sender's. replaced are the versions this machine had there before. Damage never
// wins over the version it damaged, and an old copy never over a later one. In an
// archive an edit is a conflict, unless the sender deleted the path on purpose
// and put its version there.
func compareVersions(live store.FileRow, replaced []store.FileRow, entry *sessionEntry) string {
	same, had := findContent(replaced, entry.blake3)
	switch {
	case bytesEqual(live.Blake3, entry.blake3):
		return syncproto.DispositionAlreadyCorrect
	case had && same.DamagedInto(live.Blake3, live.SizeBytes, live.MtimeNs) && same.FirstSeenRunID < live.FirstSeenRunID:
		return syncproto.DispositionSupersede
	case live.DamagedInto(entry.blake3, entry.size, entry.mtimeNs):
		return syncproto.DispositionConflict
	case bytesEqual(live.Blake3, entry.agreed):
		if entry.archived && !entry.agreedDeleted {
			return syncproto.DispositionConflict
		}
		return syncproto.DispositionSupersede
	case had && !madeFrom(replaced, entry, same):
		return syncproto.DispositionBehind
	}
	return syncproto.DispositionConflict
}

// madeFrom reports whether the sender put back its version, which this machine
// replaced long ago as same, over the later one that both agreed on.
func madeFrom(replaced []store.FileRow, entry *sessionEntry, same store.FileRow) bool {
	if len(entry.agreed) == 0 || bytesEqual(entry.agreed, entry.blake3) {
		return false
	}
	agreed, had := findContent(replaced, entry.agreed)
	return !had || agreed.StatusChangedRunID.Int64 > same.StatusChangedRunID.Int64
}

func findContent(rows []store.FileRow, blake3 []byte) (store.FileRow, bool) {
	i := slices.IndexFunc(rows, func(row store.FileRow) bool { return bytesEqual(row.Blake3, blake3) })
	if i < 0 {
		return store.FileRow{}, false
	}
	return rows[i], true
}

// classifyAbsent answers for a path where this machine has no file. The sender's
// is taken, unless it is a version of a file deleted here, and copied here when the
// volume has its content elsewhere or a deletion of this session moved it away. Where
// other machines' files stand in the way, an old copy stays out, and so does a
// new file in the place of a folder, which gets a name of its own.
func (r *peerSyncRouter) classifyAbsent(ctx context.Context, sess *peerSession, relPath string, entry *sessionEntry, replaced []store.FileRow) (string, error) {
	deleted, err := r.deletedBefore(ctx, sess, relPath, entry, replaced)
	if err != nil || deleted {
		return syncproto.DispositionDeleted, err
	}
	below, above, err := r.othersInTheWay(ctx, sess, relPath)
	if err != nil {
		return "", err
	}
	if _, had := findContent(replaced, entry.blake3); had && (below || above) {
		return syncproto.DispositionBehind, nil
	}
	if below {
		return syncproto.DispositionConflict, nil
	}
	source, err := r.srv.store.GetPresentByBlake3InVolume(ctx, sess.volumeID, entry.blake3)
	if store.IsNotFound(err) {
		source.Path, err = sess.deleted[hex.EncodeToString(entry.blake3)], nil
	}
	if err != nil {
		return "", err
	}
	if source.Path == "" {
		return syncproto.DispositionTransfer, nil
	}
	entry.copyFromPath = source.Path
	return syncproto.DispositionCopyFromExisting, nil
}

// othersInTheWay reports whether a listed file which the sender didn't bring
// stands below a folder at rel, or at the name of a folder above it.
func (r *peerSyncRouter) othersInTheWay(ctx context.Context, sess *peerSession, rel string) (below, above bool, err error) {
	rows, err := r.srv.store.ListPresentBelow(ctx, sess.volumeID, rel)
	if err != nil {
		return false, false, err
	}
	if below, err = r.anyFromOthers(ctx, sess, rows); err != nil {
		return false, false, err
	}
	rows = rows[:0]
	for folder := path.Dir(rel); folder != "."; folder = path.Dir(folder) {
		row, err := r.srv.store.GetByPath(ctx, sess.volumeID, folder)
		if err != nil && !store.IsNotFound(err) {
			return false, false, err
		}
		if err == nil && row.Status == store.StatusPresent {
			rows = append(rows, row)
		}
	}
	above, err = r.anyFromOthers(ctx, sess, rows)
	return below, above, err
}

// anyFromOthers reports whether one of the files was put in its place by anyone
// but the sender. An ignored name counts for nothing.
func (r *peerSyncRouter) anyFromOthers(ctx context.Context, sess *peerSession, rows []store.FileRow) (bool, error) {
	for _, row := range rows {
		if sess.volume.Ignored.Has(row.Path) {
			continue
		}
		run, err := r.srv.store.GetRun(ctx, cmp.Or(row.StatusChangedRunID.Int64, row.FirstSeenRunID))
		if err != nil {
			return false, fmt.Errorf("look up what put %s here: %w", row.Path, err)
		}
		if !row.OriginNodeID.Valid || run.PeerNodeID.Int64 != sess.peerNodeID {
			return true, nil
		}
	}
	return false, nil
}
