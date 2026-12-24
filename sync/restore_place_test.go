package sync

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

func blake3Of(s string) []byte {
	sum := blake3.Sum256([]byte(s))
	return sum[:]
}

// placeFixture is a target directory whose a.txt holds "old".
func placeFixture(t *testing.T, preserve bool) (restorePlacer, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	return restorePlacer{target: dir, runID: 7, preserve: preserve, landed: map[string]string{}}, dir
}

// onlyFiles asserts dir holds exactly the named entries: no temporary
// file was left behind.
func onlyFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s holds %v, want %v", dir, got, want)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestPlaceNeverLeavesAPartialFile: bytes that stop mid-stream, or that
// fail their check, never reach the path, and no temporary file stays.
func TestPlaceNeverLeavesAPartialFile(t *testing.T) {
	pl, dir := placeFixture(t, false)
	broken := io.MultiReader(strings.NewReader("new"), iotestErrReader{})
	if _, err := pl.place("a.txt", broken, nil, time.Now()); err == nil {
		t.Fatal("place of a broken stream succeeded")
	}
	if _, err := pl.place("a.txt", strings.NewReader("new"), blake3Of("other"), time.Now()); err == nil || !strings.Contains(err.Error(), "hash") {
		t.Fatalf("place of mismatching bytes = %v, want a hash refusal", err)
	}
	if got := readFile(t, filepath.Join(dir, "a.txt")); got != "old" {
		t.Fatalf("a.txt = %q after refused places, want old", got)
	}
	onlyFiles(t, dir, "a.txt")
}

type iotestErrReader struct{}

func (iotestErrReader) Read([]byte) (int, error) { return 0, errors.New("the stream broke") }

// TestPlaceReplacesOrPreserves: a scratch restore renames the new bytes
// over the path; an in-place one first moves the old file into the run's
// restore history. Either way the path ends up with the new bytes and
// their mtime.
func TestPlaceReplacesOrPreserves(t *testing.T) {
	mtime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	for _, preserve := range []bool{false, true} {
		pl, dir := placeFixture(t, preserve)
		n, err := pl.place("a.txt", strings.NewReader("new!"), blake3Of("new!"), mtime)
		if err != nil || n != 4 {
			t.Fatalf("preserve=%v: place = %d, %v", preserve, n, err)
		}
		dst := filepath.Join(dir, "a.txt")
		fi, err := os.Stat(dst)
		if err != nil || readFile(t, dst) != "new!" || !fi.ModTime().Equal(mtime) {
			t.Fatalf("preserve=%v: a.txt = %q at %v, want new! at %v", preserve, readFile(t, dst), fi.ModTime(), mtime)
		}
		if !preserve {
			onlyFiles(t, dir, "a.txt")
			continue
		}
		onlyFiles(t, dir, RestoreHistoryDirName, "a.txt")
		if got := readFile(t, filepath.Join(dir, RestoreHistoryDirName, "run-7", "a.txt")); got != "old" {
			t.Fatalf("restore history holds %q, want the replaced old", got)
		}
	}
}

// TestRestoreReplacesItsLeftover: a restore removes the staged file a killed
// one left in a directory it places into, and nothing else of a like name.
func TestRestoreReplacesItsLeftover(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, RestoreHistoryDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".squirrel-restore-1234567", ".squirrel-restore-notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("half a fi"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	pl := restorePlacer{target: dir, landed: map[string]string{}}
	if _, err := pl.place("a.txt", strings.NewReader("alpha"), nil, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}

	onlyFiles(t, dir, RestoreHistoryDirName, ".squirrel-restore-notes.txt", "a.txt")
}

// TestRestoreKeepsAFileNamedLikeItsLeftovers: an indexed file with the name of
// a staged file stays, whether the restore finds it right or places it before
// the other files of its directory.
func TestRestoreKeepsAFileNamedLikeItsLeftovers(t *testing.T) {
	const name = ".squirrel-restore-42"
	restoreOver := func(t *testing.T, s *store.Store, pair Pair, missing ...string) {
		t.Helper()
		for _, rel := range missing {
			if err := os.Remove(filepath.Join(pair.Volume.Path, rel)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Restore(context.Background(), s, pair.Volume, pair.Destination, RestoreOptions{InPlace: true}); err != nil {
			t.Fatal(err)
		}
		for rel, want := range map[string]string{name: "kept", "a.txt": "alpha"} {
			if got := readFile(t, filepath.Join(pair.Volume.Path, rel)); got != want {
				t.Errorf("without %v: %s = %q, want %q", missing, rel, got, want)
			}
		}
	}
	check := func(t *testing.T, s *store.Store, pair Pair) {
		restoreOver(t, s, pair, "a.txt")
		restoreOver(t, s, pair, "a.txt", name)
	}
	t.Run("mirror", func(t *testing.T) {
		f := setupMirrorFixtureOn(t, mirrorBackends[0])
		f.write(t, name, "kept")
		f.write(t, "a.txt", "alpha")
		f.index(t)
		f.mustPush(t)
		check(t, f.store, f.pair)
	})
	for _, threshold := range contentThresholds {
		t.Run("packed from "+threshold, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, threshold)
			f.write(t, name, "kept")
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			check(t, f.store, f.pair)
		})
	}
}

// cancelledOnce is a context that cancels itself when it is asked about after
// happened first reports true, which places a cancel inside a restore.
type cancelledOnce struct {
	context.Context
	cancel   context.CancelFunc
	happened func() bool
}

func (c cancelledOnce) Err() error {
	if c.happened() {
		c.cancel()
	}
	return c.Context.Err()
}

// interruptRestore restores pair into target, cancelled once a file matching
// pattern is there, and checks that the run is recorded as failed for it.
func interruptRestore(t *testing.T, s *store.Store, pair Pair, target, pattern string) Report {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	appeared := func() bool {
		found, _ := filepath.Glob(filepath.Join(target, pattern))
		return len(found) > 0
	}
	rep, err := Restore(cancelledOnce{ctx, cancel, appeared}, s, pair.Volume, pair.Destination, RestoreOptions{ToPath: target})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("restore = %v, want it cancelled", err)
	}
	run, err := s.GetRun(context.Background(), rep.RunID)
	if err != nil || run.Status != store.RunStatusFailed || run.Error.String != context.Canceled.Error() {
		t.Fatalf("run = %s %q, %v; want failed, context canceled", run.Status, run.Error.String, err)
	}
	return rep
}

// TestInterruptedMirrorRestore: a restore cancelled between two files writes
// no other, and one cancelled while writing a file is recorded as failed for
// the interrupt.
func TestInterruptedMirrorRestore(t *testing.T) {
	f := setupMirrorFixtureOn(t, mirrorBackends[0])
	f.write(t, "a.txt", "alpha")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fresh.Close() })

	for name, s := range map[string]*store.Store{"indexed": f.store, "walked": fresh} {
		t.Run(name, func(t *testing.T) {
			rep := interruptRestore(t, s, f.pair, t.TempDir(), "*.txt")
			if rep.Transfer.Transferred != 1 || rep.Transfer.Errors != 0 {
				t.Errorf("counters = %+v, want 1 transferred and no failure", rep.Transfer)
			}
		})
	}
	t.Run("while writing", func(t *testing.T) {
		interruptRestore(t, f.store, f.pair, t.TempDir(), ".squirrel-restore-*")
	})
}

// TestInterruptedContentRestore: a restore cancelled after its first file
// writes no other.
func TestInterruptedContentRestore(t *testing.T) {
	for name, threshold := range map[string]string{"objects": "1B", "pack": "16B"} {
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, threshold)
			f.write(t, "a.txt", "alpha")
			f.write(t, "b.txt", "beta")
			f.write(t, "copy/b.txt", "beta")
			f.write(t, "copy/a.txt", "alpha")
			f.index(t)
			f.mustPush(t)

			rep := interruptRestore(t, f.store, f.pair, t.TempDir(), "*.txt")
			if rep.Transfer.Transferred != 1 || rep.Transfer.Errors != 0 {
				t.Errorf("counters = %+v, want 1 transferred and no failure", rep.Transfer)
			}
		})
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestConcurrentRestoresNeverPlaceAPartialFile: with a second restore of a
// path half way through writing it, the first one either places its complete
// bytes or reports an error.
func TestConcurrentRestoresNeverPlaceAPartialFile(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "a.txt")
	restore := func(r io.Reader) error {
		pl := restorePlacer{target: dir, landed: map[string]string{}}
		_, err := pl.place("a.txt", r, nil, time.Unix(1, 0))
		return err
	}
	halfWritten, finish, second := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	pause := readerFunc(func([]byte) (int, error) {
		close(halfWritten)
		<-finish
		return 0, io.EOF
	})
	startSecond := readerFunc(func([]byte) (int, error) {
		go func() { second <- restore(io.MultiReader(strings.NewReader("sec"), pause, strings.NewReader("ond"))) }()
		<-halfWritten
		return 0, io.EOF
	})

	err := restore(io.MultiReader(startSecond, strings.NewReader("first")))

	got, readErr := os.ReadFile(dst)
	if complete := err == nil && string(got) == "first"; !complete && (err == nil || !errors.Is(readErr, os.ErrNotExist)) {
		t.Errorf("first restore = %v, a.txt = %q (%v); want its complete bytes, or an error and no file", err, got, readErr)
	}
	close(finish)
	if err := <-second; err != nil || readFile(t, dst) != "second" {
		t.Errorf("second restore = %v, a.txt = %q; want second", err, readFile(t, dst))
	}
	onlyFiles(t, dir, "a.txt")
}

// TestCancelledRestoreComparesNothing: a packed restore hashes the files that
// are there before writing any, and a cancel ends that too.
func TestCancelledRestoreComparesNothing(t *testing.T) {
	_, dir := placeFixture(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ar := &archiveRestore{placer: restorePlacer{target: dir}}
	var rep Report

	_, err := ar.leaveOutHeld(ctx, &rep, []restoreContent{{size: 3, blake3: blake3Of("old"), paths: []restorePath{{rel: "a.txt"}}}})

	if !errors.Is(err, context.Canceled) || rep.Transfer.Checked != 0 {
		t.Errorf("leaveOutHeld = %v, checked=%d; want cancelled, 0", err, rep.Transfer.Checked)
	}
}
