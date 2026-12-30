package sync

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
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
	index   func(t *testing.T)
	push    func(t *testing.T)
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
			return namedCase{f.src, f.index, func(t *testing.T) { f.mustPush(t) },
				func(t *testing.T, opts RestoreOptions) (Report, error) { return f.restore(t, s, opts) }}
		}
	}
	native := func(threshold string, encrypted bool) func(t *testing.T) namedCase {
		return func(t *testing.T) namedCase {
			f := setupNativeContentFixture(t, localContent, threshold)
			if encrypted {
				f.emptyRoot(t)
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
			return namedCase{f.src, f.index, func(t *testing.T) { f.mustPush(t) }, f.restore}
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

// deleteAndIndex removes the files and records them as missing, as the agent
// does on its own.
func (c namedCase) deleteAndIndex(t *testing.T, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		if err := os.Remove(filepath.Join(c.src, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	c.index(t)
}

func TestRestoreBringsBackADeletedFileNamedByItself(t *testing.T) {
	for name, setup := range namedCases() {
		if name == "mirror without index rows" {
			continue
		}
		for _, synced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, deletion synced %t", name, synced), func(t *testing.T) {
				c := setup(t)
				c.deleteAndIndex(t, "a.txt", "dir/b.txt")
				if synced {
					c.push(t)
				}
				target := t.TempDir()

				rep, err := c.restore(t, RestoreOptions{ToPath: target, Paths: []string{"a.txt", "dir", "dir/b.txt", "./a.txt"}})

				if err != nil || rep.Transfer.Transferred != 3 {
					t.Fatalf("restore = (%+v, %v), want three files", rep.Transfer, err)
				}
				if got := contentsUnder(t, target); !maps.Equal(got, namedFiles) {
					t.Errorf("restored %q, want %q", got, namedFiles)
				}
			})
		}
	}
}

// The mirror holds a later version at the path, so the version that was deleted
// is in the mirror's history alone.
func TestRestoreBringsADeletedFileBackFromTheMirrorHistory(t *testing.T) {
	f := setupMirrorFixtureOn(t, localBackend)
	for _, body := range []string{"alpha", "alpha, edited"} {
		f.write(t, "a.txt", body)
		f.index(t)
		f.mustPush(t)
	}
	f.write(t, "a.txt", "alpha")
	f.index(t)
	if err := os.Remove(filepath.Join(f.src, "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.index(t)
	target := t.TempDir()

	rep, err := f.restore(t, f.store, RestoreOptions{ToPath: target, Paths: []string{"a.txt"}})

	if err != nil || scratchFile(t, target, "a.txt") != "alpha" {
		t.Fatalf("restore = (%+v, %v), want the deleted version", rep.Transfer, err)
	}
}

func TestRestoreOfAFolderWithOnlyDeletedFilesWritesNothing(t *testing.T) {
	for name, setup := range namedCases() {
		if name == "mirror without index rows" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			c.deleteAndIndex(t, "dir/b.txt", "dir/sub/c.txt")
			target := t.TempDir()

			rep, err := c.restore(t, RestoreOptions{ToPath: target, Paths: []string{"a.txt", "dir"}})

			if err == nil || len(rep.Transfer.FailedFiles) != 1 {
				t.Fatalf("restore = (%+v, %v), want it refused", rep.Transfer, err)
			}
			for _, want := range []string{`at "dir",`, "if it is a folder whose files were deleted, name each file to bring it back"} {
				if got := rep.Transfer.FailedFiles[0].Message; !strings.Contains(got, want) {
					t.Errorf("message = %q, want %q in it", got, want)
				}
			}
			if got := contentsUnder(t, target); len(got) > 0 {
				t.Errorf("the refused restore wrote %q", got)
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

			for _, dryRun := range []bool{true, false} {
				rep, err := c.restore(t, RestoreOptions{Paths: []string{"a.txt"}, DryRun: dryRun})

				if err == nil || !strings.Contains(err.Error(), "--to <folder>") || rep.RunID != 0 {
					t.Fatalf("restore with dry run %v = (run %d, %v), want it refused before a run", dryRun, rep.RunID, err)
				}
				if _, err := os.Stat(c.src); !os.IsNotExist(err) {
					t.Errorf("the folder is there (%v), want it left missing", err)
				}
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
	if _, err := c.restore(t, RestoreOptions{Paths: []string{"."}, DryRun: true}); err != nil {
		t.Fatalf("dry run = %v", err)
	}
	if _, err := os.Stat(c.src); !os.IsNotExist(err) {
		t.Fatalf("the folder is there (%v) after a dry run", err)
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

// TestRestoreToAFolderNeverReplacesAFile pins that --to leaves a file with other
// content where it is, fails that path by name and restores the rest, that the
// dry run says so beforehand, and that a repeated restore finds the rest correct.
func TestRestoreToAFolderNeverReplacesAFile(t *testing.T) {
	for name, setup := range namedCases() {
		for scope, paths := range map[string][]string{"named": {"a.txt", "dir"}, "whole": nil} {
			t.Run(name+"/"+scope, func(t *testing.T) {
				c := setup(t)
				target := t.TempDir()
				writeFile(t, filepath.Join(target, "a.txt"), "newer notes")
				writeFile(t, filepath.Join(target, "dir", "b.txt"), "beta")
				wanted := int64(len(namedSources))
				if paths != nil {
					wanted = int64(len(namedFiles))
				}
				for i, dryRun := range []bool{true, false, false} {
					rep, err := c.restore(t, RestoreOptions{ToPath: target, Paths: paths, DryRun: dryRun})

					already := int64(1)
					if i == 2 {
						already = wanted - 1
					}
					if err == nil || rep.Status != store.RunStatusPartial || len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.FailedFiles[0].Object != "a.txt" {
						t.Fatalf("restore %d = (%s, %+v, %v), want a.txt alone failed", i, rep.Status, rep.Transfer, err)
					}
					if rep.AlreadyCorrect != already || rep.Transfer.Transferred != wanted-1-already {
						t.Errorf("restore %d wrote %d and found %d correct, want %d and %d", i, rep.Transfer.Transferred, rep.AlreadyCorrect, wanted-1-already, already)
					}
					if got := scratchFile(t, target, "a.txt"); got != "newer notes" {
						t.Fatalf("restore %d left %q at a.txt", i, got)
					}
					if got := rep.Transfer.FailedFiles[0].Message; strings.Contains(got, "--in-place") {
						t.Errorf("restore %d into another folder says %q, want no --in-place", i, got)
					}
				}
			})
		}
	}
}

// inBothRuns restores as a dry run and then for real, so that a test can hold
// both to the same result.
func (c namedCase) inBothRuns(t *testing.T, paths []string, check func(rep Report, err error)) {
	t.Helper()
	for _, dryRun := range []bool{true, false} {
		rep, err := c.restore(t, RestoreOptions{Paths: paths, DryRun: dryRun})
		check(rep, err)
		if t.Failed() {
			t.Fatalf("with dry run %v", dryRun)
		}
	}
}

func TestRestoreOfNamedPathsBringsBackWhatIsGoneWithoutInPlace(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			for _, rel := range []string{"a.txt", "dir"} {
				if err := os.RemoveAll(filepath.Join(c.src, rel)); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(c.src, "other", "d.txt"), "an edit")

			c.inBothRuns(t, []string{"a.txt", "dir"}, func(rep Report, err error) {
				if err != nil || rep.Transfer.Transferred != 3 {
					t.Errorf("restore = (%+v, %v), want three files", rep.Transfer, err)
				}
			})

			want := maps.Clone(namedSources)
			want["other/d.txt"] = "an edit"
			if got := contentsUnder(t, c.src); !maps.Equal(got, want) {
				t.Errorf("the folder holds %q, want %q", got, want)
			}
		})
	}
}

func TestRestoreOfNamedPathsKeepsAnEditedFileWithoutInPlace(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			writeFile(t, filepath.Join(c.src, "dir", "b.txt"), "an edit")
			if err := os.Remove(filepath.Join(c.src, "dir", "sub", "c.txt")); err != nil {
				t.Fatal(err)
			}

			c.inBothRuns(t, []string{"a.txt", "dir"}, func(rep Report, err error) {
				if err == nil || rep.Status != store.RunStatusPartial || len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.FailedFiles[0].Object != "dir/b.txt" {
					t.Errorf("restore = (%s, %+v, %v), want dir/b.txt alone failed", rep.Status, rep.Transfer, err)
					return
				}
				want := "--in-place replaces it and keeps the old file under " + RestoreHistoryDirName + "/"
				if got := rep.Transfer.FailedFiles[0].Message; !strings.Contains(got, want) {
					t.Errorf("message = %q, want %q in it", got, want)
				}
				if rep.AlreadyCorrect != 1 || rep.Transfer.Transferred != 1 {
					t.Errorf("wrote %d and found %d correct, want one of each", rep.Transfer.Transferred, rep.AlreadyCorrect)
				}
			})

			want := maps.Clone(namedSources)
			want["dir/b.txt"] = "an edit"
			if got := contentsUnder(t, c.src); !maps.Equal(got, want) {
				t.Errorf("the folder holds %q, want %q", got, want)
			}
		})
	}
}

// What --in-place wouldn't replace either stays without the flag named.
func TestRestoreOfNamedPathsLeavesWhatIsInTheWay(t *testing.T) {
	for _, name := range []string{"mirror", "encrypted"} {
		for way, block := range map[string]func(t *testing.T, src string) error{
			"a folder at the path": func(_ *testing.T, src string) error {
				return os.MkdirAll(filepath.Join(src, "dir", "b.txt"), 0o755)
			},
			"a link at the path": func(t *testing.T, src string) error {
				if err := os.MkdirAll(filepath.Join(src, "dir"), 0o755); err != nil {
					return err
				}
				return os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), filepath.Join(src, "dir", "b.txt"))
			},
			"a file where its folder belongs": func(_ *testing.T, src string) error {
				return os.WriteFile(filepath.Join(src, "dir"), []byte("in the way"), 0o644)
			},
		} {
			t.Run(name+"/"+way, func(t *testing.T) {
				c := namedCases()[name](t)
				if err := os.RemoveAll(filepath.Join(c.src, "dir")); err != nil {
					t.Fatal(err)
				}
				if err := block(t, c.src); err != nil {
					t.Fatal(err)
				}

				c.inBothRuns(t, []string{"dir/b.txt"}, func(rep Report, err error) {
					if err == nil || len(rep.Transfer.FailedFiles) != 1 || rep.Transfer.Transferred != 0 {
						t.Errorf("restore = (%+v, %v), want dir/b.txt failed", rep.Transfer, err)
						return
					}
					if got := rep.Transfer.FailedFiles[0].Message; !strings.Contains(got, "stays") || strings.Contains(got, "--in-place") {
						t.Errorf("message = %q, want it to stay and no flag named", got)
					}
				})
			})
		}
	}
}

func TestRestoreOfDotIntoAFolderWithFilesNeedsInPlace(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			if err := os.Remove(filepath.Join(c.src, "a.txt")); err != nil {
				t.Fatal(err)
			}

			for _, paths := range [][]string{nil, {"."}, {"./"}, {"a.txt", "."}} {
				rep, err := c.restore(t, RestoreOptions{Paths: paths})

				if err == nil || !strings.Contains(err.Error(), "--in-place") || rep.RunID != 0 {
					t.Fatalf("restore of %q = (run %d, %v), want it refused before a run", paths, rep.RunID, err)
				}
			}
			if _, err := os.Lstat(filepath.Join(c.src, "a.txt")); !os.IsNotExist(err) {
				t.Errorf("a.txt is there (%v), want the refused restores to write nothing", err)
			}
		})
	}
}

func TestRestoreOfNamedPathsRefusesAFolderWithoutAMarker(t *testing.T) {
	for name, setup := range namedCases() {
		t.Run(name, func(t *testing.T) {
			c := setup(t)
			for _, rel := range []string{volmark.MarkerName, "a.txt"} {
				if err := os.Remove(filepath.Join(c.src, rel)); err != nil {
					t.Fatal(err)
				}
			}

			c.inBothRuns(t, []string{"a.txt"}, func(rep Report, err error) {
				if err == nil || !strings.Contains(err.Error(), "has no "+volmark.MarkerName) || rep.RunID != 0 {
					t.Errorf("restore = (run %d, %v), want it refused before a run", rep.RunID, err)
				}
			})
		})
	}
}
