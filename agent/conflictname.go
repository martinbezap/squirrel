package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// maxNameBytes is the longest file name the usual file systems take.
const maxNameBytes = 255

// conflictName is the n-th name for a file called name that was edited on node
// while another version kept that name.
func conflictName(name, node string, day time.Time, n int) string {
	stem, ext := splitName(name)
	label := fmt.Sprintf(" (edited on %s, %d %s", node, day.Day(), day.Month())
	if n > 1 {
		label += fmt.Sprintf(", %d", n)
	}
	label += ")"
	return cutAtRune(stem, maxNameBytes-len(label)-len(ext)) + label + ext
}

// splitName divides name at its last dot, unless that is its first character or
// what follows leaves no room for a label.
func splitName(name string) (stem, ext string) {
	ext = path.Ext(name)
	if len(ext) == len(name) || len(ext) > maxNameBytes/2 {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}

// cutAtRune is s without the characters which end after limit bytes.
func cutAtRune(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:max(limit, 0)]
}

var conflictLabel = regexp.MustCompile(` \(edited on [A-Za-z0-9_-]+, \d{1,2} [A-Z][a-z]+(, \d+)?\)$`)

// isConflictNameOf reports whether conflictName gives candidate for name, on any
// node and day.
func isConflictNameOf(candidate, name string) bool {
	stem, ext := splitName(name)
	labelled, hasExt := strings.CutSuffix(candidate, ext)
	label := conflictLabel.FindString(labelled)
	if !hasExt || label == "" {
		return false
	}
	return strings.TrimSuffix(labelled, label) == cutAtRune(stem, maxNameBytes-len(label)-len(ext))
}

// unlabelled is name without the label of a conflict.
func unlabelled(name string) string {
	stem, ext := splitName(name)
	return conflictLabel.ReplaceAllString(stem, "") + ext
}

// keepBoth gives the sender's version of each conflicting entry a name of its
// own beside this machine's file, and returns those names. A name which an
// earlier sync gave to the same content is given again.
func (r *peerSyncRouter) keepBoth(ctx context.Context, sess *peerSession, entries []syncproto.IndexEntry) ([]string, error) {
	taken := map[string][]string{}
	for rel := range sess.dispositions {
		taken[path.Dir(rel)] = append(taken[path.Dir(rel)], path.Base(rel))
	}
	var kept []string
	for _, e := range entries {
		entry := sess.dispositions[e.Path]
		if entry.disposition != syncproto.DispositionConflict {
			continue
		}
		dir := path.Dir(e.Path)
		copied, err := r.keepUnder(ctx, sess, e.Path, entry, taken[dir])
		if errors.As(err, new(*fs.PathError)) {
			entry.block(e.Path, err)
			continue
		}
		if err != nil {
			return nil, err
		}
		taken[dir] = append(taken[dir], path.Base(entry.keptAs))
		if _, sent := sess.dispositions[entry.keptAs]; !sent {
			sess.dispositions[entry.keptAs] = copied
			kept = append(kept, entry.keptAs)
		}
	}
	return kept, nil
}

// keepUnder sets where the sender's version of rel is kept, and returns the entry
// for it. taken are names the session uses in the folder. In an archive a copy of
// a copy is named after the original.
func (r *peerSyncRouter) keepUnder(ctx context.Context, sess *peerSession, rel string, entry *sessionEntry, taken []string) (*sessionEntry, error) {
	dir, name := path.Split(rel)
	if entry.archived {
		name = unlabelled(name)
	}
	copied := *entry
	copied.disposition = syncproto.DispositionTransfer
	listed, err := r.srv.store.ListHeldInFolder(ctx, sess.volumeID, strings.TrimSuffix(dir, "/"))
	if err != nil {
		return nil, err
	}
	for _, row := range listed {
		if row.Status == store.StatusPresent && bytesEqual(row.Blake3, entry.blake3) && isConflictNameOf(path.Base(row.Path), name) {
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
		if free := conflictName(name, sess.initiatorNodeName, today, n); !slices.ContainsFunc(taken, sameName(free)) {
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
