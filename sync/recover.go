package sync

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
)

// IndexSnapshot is one ride-along index snapshot found on a destination —
// the catalog that explains the bytes stored beside it. Snapshotter writes
// these to <dest>/<volume>/.squirrel-index/ after a successful sync; this is
// the reading half, for the case the machine that wrote them is gone.
//
// TakenAt and RunID are parsed out of the filename, because snapshot names
// are deliberately lexically sortable and carry both. Either may be zero if
// a name does not follow the convention — the snapshot is still listed, and
// still restorable, because refusing to show an operator a recovery
// candidate over an unparsed filename would be the wrong trade in the one
// flow where they have least to work with.
type IndexSnapshot struct {
	Volume  string
	Name    string
	TakenAt time.Time
	RunID   int64
}

// Age reports how old the snapshot is relative to now, and whether that is
// knowable at all — an unparsed timestamp has no age, which a surface must
// say rather than render as "just now".
func (s IndexSnapshot) Age(now time.Time) (time.Duration, bool) {
	if s.TakenAt.IsZero() {
		return 0, false
	}
	return now.Sub(s.TakenAt), true
}

// DiscoverIndexSnapshots lists the ride-along index snapshots a destination
// holds for each named volume, newest first, then by volume. It is
// read-only: it lists, it does not fetch, so an operator can be told what
// is recoverable before anything is touched.
//
// A volume directory that does not exist yields no snapshots rather than an
// error — a destination that has simply never carried a given volume is a
// normal answer to "what do you have", not a failure.
func DiscoverIndexSnapshots(ctx context.Context, dest *config.Destination, volumes []string) ([]IndexSnapshot, error) {
	tr, naming, err := openForRecovery(ctx, dest, volumes...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tr.Close() }()
	var out []IndexSnapshot
	for _, vol := range volumes {
		names, err := listSnapshotNames(ctx, tr, snapshotDir(naming, vol))
		if err != nil {
			return nil, fmt.Errorf("list index snapshots for %s/%s: %w", dest.Name, vol, err)
		}
		for _, name := range names {
			out = append(out, parseSnapshotName(vol, name))
		}
	}
	sortSnapshots(out)
	return out, nil
}

// openForRecovery opens a destination to read its index snapshots. A kopia
// repository holds none.
func openForRecovery(ctx context.Context, dest *config.Destination, volumes ...string) (transport, namer, error) {
	if dest.Type == "kopia" {
		return nil, namer{}, fmt.Errorf("destination %q is a kopia repository, which holds no index snapshots — recover from a local or sftp destination", dest.Name)
	}
	return openReadOnly(ctx, dest, volumes...)
}

// sortSnapshots orders newest first, then by volume, then by name. Names
// are lexically sortable and carry the timestamp, so an unparsed name still
// lands in a stable place instead of floating.
func sortSnapshots(snaps []IndexSnapshot) {
	sort.Slice(snaps, func(i, j int) bool {
		a, b := snaps[i], snaps[j]
		if !a.TakenAt.Equal(b.TakenAt) {
			return a.TakenAt.After(b.TakenAt)
		}
		if a.Volume != b.Volume {
			return a.Volume < b.Volume
		}
		return a.Name < b.Name
	})
}

// parseSnapshotName reads the volume-scoped identity out of a snapshot
// filename of the form `index-<timestamp>-run-<id>.db`, the shape
// takeLocalSnapshot writes. Anything that does not match keeps its name
// and reports a zero time and run.
func parseSnapshotName(volume, name string) IndexSnapshot {
	snap := IndexSnapshot{Volume: volume, Name: name}
	stem := strings.TrimSuffix(strings.TrimPrefix(name, snapshotPrefix), ".db")
	stamp, run, ok := strings.Cut(stem, "-run-")
	if !ok {
		return snap
	}
	if t, err := time.Parse(snapshotTimeLayout, stamp); err == nil {
		snap.TakenAt = t.UTC()
	}
	if id, err := strconv.ParseInt(run, 10, 64); err == nil {
		snap.RunID = id
	}
	return snap
}

// snapshotDir is where a volume's ride-along snapshots lie under the root.
func snapshotDir(names namer, volume string) string {
	return path.Join(names.volumeDir(volume), IndexDirName)
}

// FetchIndexSnapshot downloads one snapshot to localPath, which must not
// exist yet. It only moves the file; validating that the bytes are a
// usable index at this binary's schema version is
// store.PreflightCheckSnapshot's job, and the caller runs it before letting
// the file near the live database.
func FetchIndexSnapshot(ctx context.Context, dest *config.Destination, snap IndexSnapshot, localPath string) error {
	if err := fetchSnapshot(ctx, dest, snap, localPath); err != nil {
		return fmt.Errorf("fetch index snapshot %s from %s: %w", snap.Name, dest.Name, err)
	}
	return nil
}

func fetchSnapshot(ctx context.Context, dest *config.Destination, snap IndexSnapshot, localPath string) error {
	tr, names, err := openForRecovery(ctx, dest, snap.Volume)
	if err != nil {
		return err
	}
	defer func() { _ = tr.Close() }()
	f, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := copyOut(ctx, tr, path.Join(snapshotDir(names, snap.Volume), snap.Name), f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// copyOut streams the file at name on tr into w.
func copyOut(ctx context.Context, tr transport, name string, w io.Writer) error {
	return copyOutPrefix(ctx, tr, name, w, -1)
}

// copyOutPrefix is copyOut of the first limit bytes, all of them when limit
// is negative.
func copyOutPrefix(ctx context.Context, tr transport, name string, w io.Writer, limit int64) error {
	rc, err := tr.Get(ctx, name)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	var src io.Reader = ctxReader{ctx: ctx, r: rc}
	if limit >= 0 {
		src = io.LimitReader(src, limit)
	}
	_, err = io.CopyBuffer(w, src, make([]byte, copyBufferSize))
	return err
}
