package sync

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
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
	return restorePlacer{target: dir, runID: 7, preserve: preserve, landed: map[string]string{}, replaced: map[string]bool{}}, dir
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

// TestPlaceKeepsOrPreserves: a scratch restore leaves a file the path holds; an
// in-place one moves it into the run's restore history, and the path ends up
// with the new bytes and their mtime.
func TestPlaceKeepsOrPreserves(t *testing.T) {
	mtime := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	scratch, dir := placeFixture(t, false)
	if _, err := scratch.place("a.txt", strings.NewReader("new!"), blake3Of("new!"), mtime); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("place over a file = %v, want it refused", err)
	}
	if got := readFile(t, filepath.Join(dir, "a.txt")); got != "old" {
		t.Fatalf("a.txt = %q, want old", got)
	}
	onlyFiles(t, dir, "a.txt")

	inPlace, dir := placeFixture(t, true)
	n, err := inPlace.place("a.txt", strings.NewReader("new!"), blake3Of("new!"), mtime)
	if err != nil || n != 4 {
		t.Fatalf("place = %d, %v", n, err)
	}
	dst := filepath.Join(dir, "a.txt")
	fi, err := os.Stat(dst)
	if err != nil || readFile(t, dst) != "new!" || !fi.ModTime().Equal(mtime) {
		t.Fatalf("a.txt = %q at %v, want new! at %v", readFile(t, dst), fi.ModTime(), mtime)
	}
	onlyFiles(t, dir, RestoreHistoryDirName, "a.txt")
	if got := readFile(t, filepath.Join(dir, RestoreHistoryDirName, "run-7", "a.txt")); got != "old" {
		t.Fatalf("restore history holds %q, want the replaced old", got)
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

// TestRestoreKeepsAFileNamedLikeItsLeftovers: a file the restore found right or
// placed itself stays, though it has the name of a staged file.
func TestRestoreKeepsAFileNamedLikeItsLeftovers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".squirrel-restore-42"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}

	pl := restorePlacer{target: dir, landed: map[string]string{}}
	if !pl.settled(&Report{}, ".squirrel-restore-42", 4, blake3Of("kept")) {
		t.Fatal("the file on disk was not found right")
	}
	for _, rel := range []string{".squirrel-restore-43", "a.txt"} {
		if _, err := pl.place(rel, strings.NewReader("placed"), nil, time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
		pl.cleared = nil
	}

	onlyFiles(t, dir, ".squirrel-restore-42", ".squirrel-restore-43", "a.txt")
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

// TestRestoreIntoTheFolderKeepsWhatItReplaces holds for a restore which needed
// no --in-place, as into a folder that was empty at its start.
func TestRestoreIntoTheFolderKeepsWhatItReplaces(t *testing.T) {
	vol := &config.Volume{Name: "pics", Path: t.TempDir()}
	writeFile(t, filepath.Join(vol.Path, "a.txt"), "saved meanwhile")
	placer := newRestorePlacer(vol, restoreRun{id: 7, inPlace: true}, RestoreOptions{})

	if _, err := placer.place("a.txt", strings.NewReader("restored"), nil, time.Now()); err != nil {
		t.Fatal(err)
	}

	kept, err := os.ReadFile(filepath.Join(vol.Path, RestoreHistoryDirName, "run-7", "a.txt"))
	if err != nil || string(kept) != "saved meanwhile" {
		t.Fatalf("history = %q, %v", kept, err)
	}
}

// TestRestoreLeavesAFileSavedWhileItPlaces pins that a file saved at the path
// while a restore replaces it stays there, that the old one is in the restore
// history, and that the file fails. The saver creates the file only where none
// is, so it gets in once the old version has moved aside.
func TestRestoreLeavesAFileSavedWhileItPlaces(t *testing.T) {
	vol := &config.Volume{Name: "pics", Path: t.TempDir()}
	placer := newRestorePlacer(vol, restoreRun{id: 7, inPlace: true}, RestoreOptions{})
	path := filepath.Join(vol.Path, "a.txt")
	history := filepath.Join(vol.Path, RestoreHistoryDirName)
	for range 2000 {
		if err := errors.Join(os.RemoveAll(history), os.WriteFile(path, []byte("old"), 0o644)); err != nil {
			t.Fatal(err)
		}
		stop, saved := make(chan struct{}), make(chan bool)
		go saveOnceThePathIsFree(path, stop, saved)
		_, err := placer.place("a.txt", strings.NewReader("restored"), nil, time.Now())
		close(stop)
		if !<-saved {
			continue
		}
		if !errors.Is(err, fs.ErrExist) || !strings.Contains(err.Error(), "and it stays") {
			t.Fatalf("place = %v, want the file named as failed", err)
		}
		if got := readFile(t, path); got != "saved" {
			t.Errorf("the path holds %q, want the save", got)
		}
		if got := readFile(t, filepath.Join(history, "run-7", "a.txt")); got != "old" {
			t.Errorf("the restore history holds %q, want the old version", got)
		}
		onlyFiles(t, vol.Path, RestoreHistoryDirName, "a.txt")
		return
	}
	t.Fatal("no save landed while a restore ran")
}

func saveOnceThePathIsFree(path string, stop <-chan struct{}, saved chan<- bool) {
	for {
		select {
		case <-stop:
			saved <- false
			return
		default:
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			continue
		}
		_, err = f.WriteString("saved")
		saved <- errors.Join(err, f.Close()) == nil
		return
	}
}

// TestInterruptedListIsRecordedAsFailed: an interrupt while the machine's list
// is still to come ends the run as failed.
func TestInterruptedListIsRecordedAsFailed(t *testing.T) {
	s := openStoreWithName(t, filepath.Join(t.TempDir(), "index.db"), "lap")
	ctx, interrupt := context.WithCancel(context.Background())
	hub := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		interrupt()
		<-r.Context().Done()
	}))
	defer hub.Close()
	vol := &config.Volume{Name: "pics", Path: filepath.Join(t.TempDir(), "pics")}
	endpoint, err := url.Parse(hub.URL)
	if err != nil {
		t.Fatal(err)
	}

	rep, err := RestoreFromNode(ctx, s, vol, &config.Node{Name: "hub", Endpoint: endpoint}, RestoreOptions{})

	run, getErr := s.GetRun(context.Background(), rep.RunID)
	if err == nil || getErr != nil || run.Status != store.RunStatusFailed {
		t.Fatalf("restore = %v, run = %+v, %v", err, run, getErr)
	}
}
