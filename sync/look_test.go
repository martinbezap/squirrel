package sync

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// proofsAt are the records on dest of each path's content, one list per path,
// as offload hands them to a look.
func proofsAt(t *testing.T, s *store.Store, volumeID int64, dest string, paths ...string) [][]store.Proof {
	t.Helper()
	files := make([][]store.Proof, len(paths))
	for i, p := range paths {
		row, err := s.GetByPath(context.Background(), volumeID, p)
		if err != nil {
			t.Fatalf("GetByPath(%s): %v", p, err)
		}
		if files[i], err = s.ContentProofs(context.Background(), row.ContentID, dest); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// lookThrough is the look at dest with its open root wrapped, for a source
// folder outside it.
func lookThrough(t *testing.T, dest *config.Destination, wrap func(transport) transport) destinationLook {
	return destinationLook{dest: dest, source: t.TempDir(), timeout: DefaultStallTimeout,
		open: func(ctx context.Context, d *config.Destination, volumes ...string) (transport, namer, error) {
			tr, names, err := openReadOnly(ctx, d, volumes...)
			if err != nil {
				return nil, namer{}, err
			}
			return wrap(tr), names, nil
		}}
}

// countedStats counts the Stats of each name.
type countedStats struct {
	transport
	stats map[string]int
}

func (c countedStats) Stat(ctx context.Context, name string) (entry, error) {
	c.stats[name]++
	return c.transport.Stat(ctx, name)
}

func requireAllSeen(t *testing.T, unseen []error, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("look: %v", err)
	}
	for i, e := range unseen {
		if e != nil {
			t.Errorf("file %d: %v, want it seen", i, e)
		}
	}
}

func TestDestinationLookStatsEachObjectAndPackOnce(t *testing.T) {
	big := "a file above the pack threshold"
	f, _ := pushed(t, "8B", map[string]string{"a.txt": "one", "b.txt": "two", "twin.txt": "one", "big.txt": big, "copy.txt": big})
	files := proofsAt(t, f.store, f.volumeID(t), "vault", "a.txt", "b.txt", "twin.txt", "big.txt", "copy.txt")
	stats := map[string]int{}
	l := lookThrough(t, f.pair.Destination, func(tr transport) transport { return countedStats{tr, stats} })

	unseen, err := l.look(context.Background(), "pics", "", files)
	requireAllSeen(t, unseen, err)
	if len(stats) != 2 {
		t.Errorf("stats = %v, want one pack and one object", stats)
	}
	for name, n := range stats {
		if n != 1 {
			t.Errorf("%s was looked at %d times", name, n)
		}
	}
}

func TestDestinationLookAcceptsAnyOneRecordThatHolds(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "twin")
	f.write(t, "b.txt", "twin")
	f.index(t)
	f.mustPush(t)
	f.write(t, "a.txt", "changed since")
	f.index(t)
	f.mustPush(t)
	look := func() error {
		t.Helper()
		unseen, err := DestinationLook(f.pair.Destination, f.src)(context.Background(), "pics", "",
			proofsAt(t, f.store, f.volumeID(t), "usb", "b.txt"))
		if err != nil {
			t.Fatalf("look: %v", err)
		}
		return unseen[0]
	}

	if err := os.Remove(f.dest("b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := look(); err != nil {
		t.Fatalf("with the copy in the history left: %v, want it seen", err)
	}
	if err := os.WriteFile(f.dest("b.txt"), []byte("another size"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.dest(HistoryDirName)); err != nil {
		t.Fatal(err)
	}
	if err := look(); !errors.Is(err, store.ErrNotAsRecorded) {
		t.Fatalf("with no copy left: %v, want %v", err, store.ErrNotAsRecorded)
	}
}

func TestDestinationLookKeepsOnlyTheFileItCannotStat(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.write(t, "locked/b.txt", "bravo")
	f.index(t)
	f.mustPush(t)
	files := proofsAt(t, f.store, f.volumeID(t), "usb", "a.txt", "locked/b.txt")
	if err := os.Chmod(f.dest("locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.dest("locked"), 0o755) })

	unseen, err := DestinationLook(f.pair.Destination, f.src)(context.Background(), "pics", "", files)
	if err != nil || unseen[0] != nil {
		t.Fatalf("look = %v, %v; want a.txt seen", unseen, err)
	}
	if unseen[1] == nil || errors.Is(unseen[1], store.ErrNotAsRecorded) {
		t.Errorf("locked/b.txt = %v, want the permission error", unseen[1])
	}
}

func TestDestinationLookEndsWhenInterrupted(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha"})
	files := proofsAt(t, f.store, f.volumeID(t), "vault", "a.txt")
	release := make(chan struct{})
	defer close(release)
	ctx, interrupt := context.WithCancel(context.Background())
	l := lookThrough(t, f.pair.Destination, func(tr transport) transport {
		time.AfterFunc(20*time.Millisecond, interrupt)
		return blockingTransport{tr, release}
	})

	unseen, err := l.look(ctx, "pics", "", files)
	if !errors.Is(err, context.Canceled) || unseen != nil {
		t.Errorf("look = %v, %v; want %v", unseen, err, context.Canceled)
	}
}

func TestDestinationLookGivesUpOnAHungDisk(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha", "b.txt": "bravo"})
	files := proofsAt(t, f.store, f.volumeID(t), "vault", "a.txt", "b.txt")
	release, check := make(chan struct{}), checkOutside
	t.Cleanup(func() {
		close(release)
		for stalledCounter("vault").Load() > 0 {
			time.Sleep(time.Millisecond)
		}
		checkOutside = check
	})
	checkOutside = func(string, string, string) error { <-release; return nil }
	hungCheck := lookThrough(t, f.pair.Destination, func(tr transport) transport { return tr })
	hungCheck.timeout = 500 * time.Millisecond

	hungStat := lookThrough(t, f.pair.Destination, func(tr transport) transport {
		return stallTransport{transport: blockingTransport{tr, release}, timeout: 50 * time.Millisecond, stalled: stalledCounter("vault")}
	})
	hungOpen := destinationLook{dest: f.pair.Destination, timeout: 50 * time.Millisecond,
		open: func(context.Context, *config.Destination, ...string) (transport, namer, error) {
			<-release
			return nil, namer{}, errors.New("released")
		}}
	for name, l := range map[string]destinationLook{"a file": hungStat, "the root": hungOpen, "where a file lies": hungCheck} {
		unseen, err := l.look(context.Background(), "pics", "", files)
		if !errors.Is(err, errTransportStalled) || unseen != nil {
			t.Errorf("hang on %s: look = %v, %v; want %v", name, unseen, err, errTransportStalled)
		}
	}
}

func TestDestinationLookRefusesWhenItCannotPlaceTheSource(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	files := proofsAt(t, f.store, f.volumeID(t), "usb", "a.txt")

	unseen, err := DestinationLook(f.pair.Destination, filepath.Join(f.src, "gone"))(context.Background(), "pics", "", files)
	if !errors.Is(err, fs.ErrNotExist) || unseen != nil {
		t.Errorf("look = %v, %v; want %v", unseen, err, fs.ErrNotExist)
	}
}

// TestRequireOutsideFollowsARelativeRootPhysically: the working directory is a
// symlink into the source folder, and the root is named from there.
func TestRequireOutsideFollowsARelativeRootPhysically(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "pics")
	if err := os.MkdirAll(filepath.Join(source, "sub", "usb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(source, "sub"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "link"))

	if err := requireOutside(source, "usb", "."); !errors.Is(err, store.ErrInsideSource) {
		t.Errorf("requireOutside = %v, want %v", err, store.ErrInsideSource)
	}
}
