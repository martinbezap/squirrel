package sync

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
)

var namedSources = map[string]string{
	"a.txt": "alpha", "dir/b.txt": "beta", "dir/sub/c.txt": "gamma",
	"direct.txt": "beside dir", "other/d.txt": "delta",
}

var namedFiles = map[string]string{"a.txt": "alpha", "dir/b.txt": "beta", "dir/sub/c.txt": "gamma"}

// namedCase is one folder that was pushed to a destination, and the way to
// restore it from there.
type namedCase struct {
	src     string
	restore func(t *testing.T, opts RestoreOptions) (Report, error)
}

func namedCases() map[string]func(t *testing.T) namedCase {
	mirror := func(freshIndex bool) func(t *testing.T) namedCase {
		return func(t *testing.T) namedCase {
			f := setupMirrorFixtureOn(t, localBackend)
			for rel, body := range namedSources {
				f.write(t, rel, body)
			}
			f.index(t)
			f.mustPush(t)
			s := f.store
			if freshIndex {
				fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = fresh.Close() })
				s = fresh
			}
			return namedCase{f.src, func(t *testing.T, opts RestoreOptions) (Report, error) { return f.restore(t, s, opts) }}
		}
	}
	native := func(threshold string, encrypted bool) func(t *testing.T) namedCase {
		return func(t *testing.T) namedCase {
			f := setupNativeContentFixture(t, localContent, threshold)
			if encrypted {
				f.encrypt(t)
			}
			for rel, body := range namedSources {
				f.write(t, rel, body)
			}
			f.index(t)
			if encrypted {
				f.mustInit(t)
			} else {
				f.mustPush(t)
			}
			return namedCase{f.src, f.restore}
		}
	}
	return map[string]func(t *testing.T) namedCase{
		"mirror":                    mirror(false),
		"mirror without index rows": mirror(true),
		"objects":                   native("1B", false),
		"packs":                     native("1KiB", false),
		"encrypted":                 native(encryptedThreshold, true),
	}
}

// contentsUnder maps every file below root, but squirrel's own, to its content.
func contentsUnder(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), ".squirrel") {
			return fs.SkipDir
		}
		if d.IsDir() || strings.HasPrefix(d.Name(), ".squirrel") {
			return nil
		}
		body, err := os.ReadFile(p)
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		out[filepath.ToSlash(rel)] = string(body)
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return out
}

func TestRestoreOfNamedPathsBringsBackThoseAlone(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			target := t.TempDir()

			rep, err := c.restore(t, RestoreOptions{ToPath: target, Paths: []string{"a.txt", "./dir/"}})

			if err != nil || rep.Transfer.Transferred != 3 {
				t.Fatalf("restore = (%+v, %v), want three files", rep.Transfer, err)
			}
			if got := contentsUnder(t, target); !maps.Equal(got, namedFiles) {
				t.Errorf("restored %q, want %q", got, namedFiles)
			}
		})
	}
}

func TestRestoreOfANamedPathThatMatchesNothingWritesNothing(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			target := t.TempDir()

			rep, err := c.restore(t, RestoreOptions{ToPath: target, Paths: []string{"a.txt", "no/such", "di"}})

			if err == nil || len(rep.Transfer.FailedFiles) != 1 {
				t.Fatalf("restore = (%+v, %v), want it refused", rep.Transfer, err)
			}
			for _, want := range []string{`"no/such", "di"`, "nothing was written"} {
				if got := rep.Transfer.FailedFiles[0].Message; !strings.Contains(got, want) {
					t.Errorf("reason = %q, want %q in it", got, want)
				}
			}
			if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
				t.Errorf("target holds %v (%v), want nothing", entries, err)
			}
		})
	}
}

func TestRestoreOfNamedPathsInPlaceLeavesTheRest(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			if err := os.WriteFile(filepath.Join(c.src, "a.txt"), []byte("an edit"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(c.src, "other", "d.txt"), []byte("another edit"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(c.src, "dir", "b.txt")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(c.src, "direct.txt")); err != nil {
				t.Fatal(err)
			}

			rep, err := c.restore(t, RestoreOptions{InPlace: true, Paths: []string{"a.txt", "dir"}})

			if err != nil || rep.Transfer.Transferred != 2 || rep.AlreadyCorrect != 1 {
				t.Fatalf("restore = (%+v, %v), want two files and one already there", rep.Transfer, err)
			}
			want := maps.Clone(namedFiles)
			want["other/d.txt"] = "another edit"
			if got := contentsUnder(t, c.src); !maps.Equal(got, want) {
				t.Errorf("the folder holds %q, want %q", got, want)
			}
		})
	}
}

// Naming every file of a folder that is missing would mark it as the volume, and
// the next index would record the rest of the volume as deleted.
func TestRestoreOfNamedPathsDoesNotStartAFolder(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			if err := os.RemoveAll(c.src); err != nil {
				t.Fatal(err)
			}

			rep, err := c.restore(t, RestoreOptions{Paths: []string{"a.txt"}})

			if err == nil || !strings.Contains(err.Error(), "--to <folder>") || rep.RunID != 0 {
				t.Fatalf("restore = (run %d, %v), want it refused before a run", rep.RunID, err)
			}
			if _, err := os.Stat(c.src); !os.IsNotExist(err) {
				t.Errorf("the folder is there (%v), want it left missing", err)
			}
		})
	}
}

// The "." of the path rules is the whole folder, which a restore may start.
func TestRestoreOfDotIsTheWholeFolder(t *testing.T) {
	c := namedCases()["mirror"](t)
	if err := os.RemoveAll(c.src); err != nil {
		t.Fatal(err)
	}

	rep, err := c.restore(t, RestoreOptions{Paths: []string{"."}})

	if err != nil || rep.Transfer.Transferred != int64(len(namedSources)) {
		t.Fatalf("restore = (%+v, %v), want the whole folder", rep.Transfer, err)
	}
}

// A run number from the clock would let a rebuilt machine sync to its hub
// before it has the whole folder back.
func TestRestoreOfNamedPathsTakesAnOrdinaryRunNumber(t *testing.T) {
	c := namedCases()["mirror without index rows"](t)

	rep, err := c.restore(t, RestoreOptions{ToPath: t.TempDir(), Paths: []string{"a.txt"}})

	if err != nil || rep.RunID >= time.Now().Unix() {
		t.Fatalf("restore = (run %d, %v), want an ordinary run number", rep.RunID, err)
	}
}
