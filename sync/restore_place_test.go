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
	return restorePlacer{target: dir, runID: 7, preserve: preserve}, dir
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

	pl := restorePlacer{target: dir}
	if _, err := pl.place("a.txt", strings.NewReader("alpha"), nil, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}

	onlyFiles(t, dir, RestoreHistoryDirName, ".squirrel-restore-notes.txt", "a.txt")
}

// interrupted reports itself cancelled to code that asks between files. Its
// Done channel stays open, so the run row is still written.
type interrupted struct{ context.Context }

func (interrupted) Err() error { return context.Canceled }

// checkInterrupted restores files that are all already right on an interrupted
// context: the restore fails without having compared any of them.
func checkInterrupted(t *testing.T, restore func(context.Context) (Report, error)) {
	t.Helper()
	rep, err := restore(interrupted{context.Background()})
	if !errors.Is(err, context.Canceled) || rep.Status != store.RunStatusFailed || rep.AlreadyCorrect != 0 {
		t.Fatalf("restore = %v, status %s, already_correct=%d; want cancelled, failed, 0", err, rep.Status, rep.AlreadyCorrect)
	}
}

func TestInterruptedMirrorRestoreFails(t *testing.T) {
	f := setupMirrorFixtureOn(t, mirrorBackends[0])
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)

	checkInterrupted(t, func(ctx context.Context) (Report, error) {
		return Restore(ctx, f.store, nil, f.pair.Volume, f.pair.Destination, RestoreOptions{InPlace: true})
	})
}

func TestInterruptedContentRestoreFails(t *testing.T) {
	for _, layout := range contentLayouts {
		t.Run(layout, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, layout)
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)

			checkInterrupted(t, func(ctx context.Context) (Report, error) {
				return Restore(ctx, f.store, nil, f.pair.Volume, f.pair.Destination, RestoreOptions{InPlace: true})
			})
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
		pl := restorePlacer{target: dir}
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
