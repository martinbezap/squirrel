package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

const dayLayout = "2 January 2006"

// indexSourceNotePattern reads the note which `squirrel restore --whole-computer` records for the
// index it installs. A snapshot found on a destination is named index-*.db, and
// one of squirrel's own has no space in its name.
var indexSourceNotePattern = regexp.MustCompile(`^snapshot=(index-\S*\.db) taken_at=(\S+) volume=\S+ destination=(\S+)$`)

// backupLabel says which backup the note of a TransitionRecoverIndex entry
// names: its day or else its file, and the destination it came from. Any other
// note is the file name `db restore` was given, shown whole.
func backupLabel(note string) string {
	m := indexSourceNotePattern.FindStringSubmatch(note)
	if m == nil {
		return "the backup file " + strings.TrimPrefix(note, "snapshot=")
	}
	if takenAt, err := time.Parse(time.RFC3339, m[2]); err == nil {
		return "the backup of " + takenAt.Format(dayLayout) + ", from " + m[3]
	}
	return "the backup file " + m[1] + ", from " + m[3]
}

// IndexRestoreLine says which backup the index was last restored from, as a line
// of its own which is fit for a terminal. It is empty for an index which never
// was.
func IndexRestoreLine(ctx context.Context, s *store.Store) (string, error) {
	entry, err := s.LatestIndexRestore(ctx)
	if store.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look up the index restore: %w", err)
	}
	return fmt.Sprintf("index restored from %s (run %d on %s)\n",
		Printable(backupLabel(entry.Note.String)), entry.RunID, time.Unix(0, entry.AtNs).UTC().Format(dayLayout)), nil
}

// IndexSnapshot is one ride-along index snapshot found on a destination —
// the catalog that explains the bytes stored beside it. Snapshotter writes
// these to <dest>/<volume>/.squirrel-index/ after a successful sync; this is
// the reading half, for the case the machine that wrote them is gone.
//
// TakenAt and RunID are parsed out of the filename, because snapshot names
// are deliberately lexically sortable and carry both. Either may be zero if
// a name does not follow the convention — the snapshot is still listed, and
// still restorable, because refusing to show an operator a restore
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
// can be restored before anything is touched.
//
// A volume directory that does not exist yields no snapshots rather than an
// error — a destination that has simply never carried a given volume is a
// normal answer to "what do you have", not a failure.
func DiscoverIndexSnapshots(ctx context.Context, dest *config.Destination, volumes []string) ([]IndexSnapshot, error) {
	tr, naming, err := openForSnapshots(ctx, dest, volumes...)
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

// openForSnapshots opens a destination to read its index snapshots. A kopia
// repository holds none.
func openForSnapshots(ctx context.Context, dest *config.Destination, volumes ...string) (transport, namer, error) {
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
	tr, names, err := openForSnapshots(ctx, dest, snap.Volume)
	if err != nil {
		return err
	}
	defer func() { _ = tr.Close() }()
	f, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	dir := snapshotDir(names, snap.Volume)
	if err := copyOut(ctx, tr, path.Join(dir, snap.Name), f); err != nil {
		_ = f.Close()
		return explainUnopened(ctx, tr, dir, snap.Name, err)
	}
	return f.Close()
}

// explainUnopened says what to do about a snapshot that does not decrypt,
// and leaves every other failure as it is.
func explainUnopened(ctx context.Context, tr transport, dir, name string, readErr error) error {
	if !noKeyOpens(readErr) {
		var damaged undecryptableError
		if errors.As(readErr, &damaged) {
			return fmt.Errorf("the index snapshot is damaged, and --snapshot installs another one: %w", readErr)
		}
		return readErr
	}
	advice := "no older snapshot of this volume opens with it"
	older, err := olderSnapshotsThatOpen(ctx, tr, dir, name)
	switch {
	case err != nil:
		advice = fmt.Sprintf("looking for an older snapshot that opens failed: %v", err)
	case len(older) > 0:
		advice = "these older ones open with it, newest first, and --snapshot picks one: " + strings.Join(older, ", ")
	}
	return fmt.Errorf("%w: the key file does not hold the key this index snapshot was written with, or the snapshot is damaged. A recovery kit can be older than the newest key; %s", readErr, advice)
}

func noKeyOpens(err error) bool {
	var noKey *age.NoIdentityMatchError
	return errors.As(err, &noKey)
}

// KeyFileOpensSnapshot reports whether a key in the key file opens snap,
// reading its header alone.
func KeyFileOpensSnapshot(ctx context.Context, dest *config.Destination, snap IndexSnapshot) (bool, error) {
	tr, names, err := openForSnapshots(ctx, dest, snap.Volume)
	if err != nil {
		return false, err
	}
	defer func() { _ = tr.Close() }()
	rc, err := tr.Get(ctx, path.Join(snapshotDir(names, snap.Volume), snap.Name))
	switch {
	case noKeyOpens(err):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, rc.Close()
}

// olderSnapshotsThatOpen names the snapshots in dir taken before name that
// the key file opens, newest first. Only their headers are read.
func olderSnapshotsThatOpen(ctx context.Context, tr transport, dir, name string) ([]string, error) {
	names, err := listSnapshotNames(ctx, tr, dir)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	slices.Reverse(names)
	var out []string
	for _, n := range names {
		if n >= name {
			continue
		}
		rc, err := tr.Get(ctx, path.Join(dir, n))
		switch {
		case err == nil:
			_ = rc.Close()
			out = append(out, n)
		case !noKeyOpens(err):
			return nil, err
		}
	}
	return out, nil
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
