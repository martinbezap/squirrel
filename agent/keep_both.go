package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// keepBoth gives the sender's version of each conflicting entry a name of its
// own beside this machine's file, and returns those names. It gives one to the
// file which makes way for a returning version too. A name which an earlier sync
// gave to the same content is given again.
func (r *peerSyncRouter) keepBoth(ctx context.Context, sess *peerSession, entries []syncproto.IndexEntry) ([]string, error) {
	taken := map[string][]string{}
	for rel := range sess.dispositions {
		taken[path.Dir(rel)] = append(taken[path.Dir(rel)], path.Base(rel))
	}
	var kept []string
	for _, e := range entries {
		entry, dir := sess.dispositions[e.Path], path.Dir(e.Path)
		var copied *sessionEntry
		var err error
		switch {
		case entry.disposition == syncproto.DispositionConflict:
			copied, err = r.keepUnder(ctx, sess, e.Path, entry, sess.initiatorNodeName, taken[dir])
		case entry.disposition == syncproto.DispositionSupersede && entry.restores:
			moved := &sessionEntry{blake3: entry.priorRow.Blake3, archived: true}
			_, err = r.keepUnder(ctx, sess, e.Path, moved, sess.selfName, taken[dir])
			entry.keptAs = moved.keptAs
		default:
			continue
		}
		if errors.As(err, new(*fs.PathError)) {
			entry.block(e.Path, err)
			continue
		}
		if err != nil {
			return nil, err
		}
		taken[dir] = append(taken[dir], path.Base(entry.keptAs))
		if _, sent := sess.dispositions[entry.keptAs]; !sent && copied != nil {
			sess.dispositions[entry.keptAs] = copied
			kept = append(kept, entry.keptAs)
		}
	}
	return kept, nil
}

// keepUnder sets where entry's version of rel is kept, and returns the entry for
// it. node edited that version, and taken are names the session uses in the
// folder. In an archive a copy of a copy is named after the original.
func (r *peerSyncRouter) keepUnder(ctx context.Context, sess *peerSession, rel string, entry *sessionEntry, node string, taken []string) (*sessionEntry, error) {
	dir, name := path.Split(rel)
	if entry.archived {
		name = syncproto.Unlabelled(name)
	}
	copied := *entry
	copied.disposition, copied.agreedDeleted = syncproto.DispositionTransfer, false
	listed, err := r.srv.store.ListHeldInFolder(ctx, sess.volumeID, strings.TrimSuffix(dir, "/"))
	if err != nil {
		return nil, err
	}
	for _, row := range listed {
		if row.Status == store.StatusPresent && bytesEqual(row.Blake3, entry.blake3) && syncproto.IsConflictNameOf(path.Base(row.Path), name) {
			copied.disposition, entry.keptAs = syncproto.DispositionAlreadyCorrect, row.Path
			return &copied, nil
		}
		taken = append(taken, path.Base(row.Path))
	}
	onDisk, err := os.ReadDir(filepath.Join(sess.volume.Path, dir))
	if err != nil {
		return nil, err
	}
	for _, e := range onDisk {
		taken = append(taken, e.Name())
	}
	today := time.Now()
	for n := 1; entry.keptAs == ""; n++ {
		if free := syncproto.ConflictName(name, node, today, n); !slices.ContainsFunc(taken, sameName(free)) {
			entry.keptAs = dir + free
		}
	}
	return &copied, nil
}

// sameName tests for name in any spelling which a disk may take for it.
func sameName(name string) func(string) bool {
	folded := norm.NFC.String(name)
	return func(other string) bool { return strings.EqualFold(norm.NFC.String(other), folded) }
}
