package main

import (
	"cmp"
	"database/sql"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/volmark"
)

// lookLayouts are the destination layouts on a local disk that offload frees on.
var lookLayouts = []string{"mirror", "encrypted"}

// lookFiles are one file that a packed destination bundles into a pack and one
// that it stores as an object of its own.
var lookFiles = map[string]string{"a.txt": "alpha", "big.txt": asObject("a file above the pack threshold")}

// lookFixture is a set of folders that sync to one destination on a local disk,
// which each of them requires before offload.
type lookFixture struct {
	t                        *testing.T
	dir, config, root, table string
	// below is the directory under dir that holds the folders.
	below         string
	volumes       []string
	rootsPutAside int
	// keyed is the directory an encrypted destination holds each volume in.
	keyed map[string]string
}

func (f *lookFixture) folder(volume string) string {
	return filepath.Join(f.dir, f.below, volume)
}

func newLookFixture(t *testing.T, layout string, volumes ...string) *lookFixture {
	t.Helper()
	dir := t.TempDir()
	f := &lookFixture{t: t, dir: dir, config: filepath.Join(dir, "config.toml"), volumes: volumes, keyed: map[string]string{}}
	f.table = fmt.Sprintf("type = \"local\"\nformat = %q", layout)
	for _, v := range volumes {
		if err := os.Mkdir(f.folder(v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.pointAt(filepath.Join(dir, "usb"))
	if layout == "encrypted" {
		giveCheckedTestKey(t, f.config)
	}
	return f
}

// pointAt writes the config with the destination's root at root.
func (f *lookFixture) pointAt(root string) {
	f.t.Helper()
	f.root = root
	body := fmt.Sprintf("db = %q\n\n[destinations.usb]\n%s\nroot = %q\n", filepath.Join(f.dir, "index.db"), f.table, root)
	for _, v := range f.volumes {
		body += fmt.Sprintf("\n[volumes.%s]\npath = %q\nsync_to = [\"usb\"]\noffload_requires = [\"usb\"]\noffload_min_age = \"0s\"\n", v, f.folder(v))
	}
	writeTestFile(f.t, f.config, body)
}

func (f *lookFixture) run(args ...string) string {
	f.t.Helper()
	return runCLI(f.t, append([]string{"--config", f.config}, args...)...)
}

func (f *lookFixture) fails(args ...string) string {
	f.t.Helper()
	out, _ := runCLIExpectErr(f.t, append([]string{"--config", f.config}, args...)...)
	return out
}

// backUp writes files into the folder and syncs them to the destination.
func (f *lookFixture) backUp(volume string, files map[string]string) {
	f.t.Helper()
	for name, body := range files {
		writeTestFile(f.t, filepath.Join(f.folder(volume), name), body)
	}
	f.run("index", volume)
	f.run("sync", volume, "--init")
	f.findHeld(volume)
}

// findHeld notes which directory of the root the volume's first sync marked. An
// encrypted destination seals the marker, so the directory is told apart by
// being new.
func (f *lookFixture) findHeld(volume string) {
	f.t.Helper()
	markers, err := filepath.Glob(filepath.Join(f.root, "*", volmark.MarkerName))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, path := range markers {
		dir := filepath.Base(filepath.Dir(path))
		if f.keyed[volume] == "" && !slices.Contains(slices.Collect(maps.Values(f.keyed)), dir) {
			f.keyed[volume] = dir
		}
	}
}

// held is the directory of the root that the destination holds the volume in.
func (f *lookFixture) held(volume string) string {
	return filepath.Join(f.root, cmp.Or(f.keyed[volume], volume))
}

func (f *lookFixture) requireKept(volume string, files map[string]string, out string) {
	f.t.Helper()
	for name := range files {
		if _, err := os.Stat(filepath.Join(f.folder(volume), name)); err != nil {
			f.t.Errorf("offload freed %s/%s: %v\n%s", volume, name, err, out)
		}
	}
}

// requireFreed fails unless every one of the files of pics is gone.
func (f *lookFixture) requireFreed(files map[string]string, out string) {
	f.t.Helper()
	for name := range files {
		if _, err := os.Stat(filepath.Join(f.folder("pics"), name)); err == nil {
			f.t.Errorf("offload kept pics/%s\n%s", name, out)
		}
	}
}

// takeStoredFiles moves every copy, object and pack off the destination, and
// returns what brings them back. Squirrel's markers, maps and receipts stay.
func (f *lookFixture) takeStoredFiles() (back func()) {
	f.t.Helper()
	aside, taken := f.t.TempDir(), []string{}
	err := filepath.WalkDir(f.root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case strings.HasPrefix(d.Name(), ".squirrel-") && d.IsDir():
			return filepath.SkipDir
		case d.IsDir() || strings.HasPrefix(d.Name(), ".squirrel-") || strings.HasPrefix(d.Name(), "map-") || strings.HasPrefix(d.Name(), "run-"):
			return nil
		}
		taken = append(taken, path)
		return os.Rename(path, filepath.Join(aside, strconv.Itoa(len(taken))))
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return func() {
		for i, path := range taken {
			f.move(filepath.Join(aside, strconv.Itoa(i+1)), path)
		}
	}
}

// putAside moves the destination's root away, leaves an empty folder in its
// place, and returns what brings it back.
func (f *lookFixture) putAside() (back func()) {
	f.t.Helper()
	f.rootsPutAside++
	away := fmt.Sprintf("%s.away-%d", f.root, f.rootsPutAside)
	f.move(f.root, away)
	if err := os.Mkdir(f.root, 0o755); err != nil {
		f.t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(f.root); err != nil {
			f.t.Fatal(err)
		}
		f.move(away, f.root)
	}
}

func (f *lookFixture) move(from, to string) {
	f.t.Helper()
	if err := os.Rename(from, to); err != nil {
		f.t.Fatal(err)
	}
}

func (f *lookFixture) markAs(volume, named string) {
	f.t.Helper()
	dir := f.held(volume)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := volmark.Write(dir, volmark.Marker{Volume: named}); err != nil {
		f.t.Fatal(err)
	}
}

func forEachLookLayout(t *testing.T, test func(t *testing.T, f *lookFixture)) {
	t.Helper()
	for _, layout := range lookLayouts {
		t.Run(layout, func(t *testing.T) {
			f := newLookFixture(t, layout, "pics")
			f.backUp("pics", lookFiles)
			f.run("verify", "usb")
			test(t, f)
		})
	}
}

func TestCLIOffloadKeepsFilesDeletedAtTheDestination(t *testing.T) {
	forEachLookLayout(t, func(t *testing.T, f *lookFixture) {
		f.takeStoredFiles()

		out := f.run("offload", "pics", ".")
		f.requireKept("pics", lookFiles, out)
		if !strings.Contains(out, "squirrel verify usb") {
			t.Errorf("the refusal names no verify:\n%s", out)
		}
	})
}

// TestCLIOffloadFreesAfterTheAdviceForLostPackedFiles does what the refusal
// says, in its order: verify, put the files back, verify again.
func TestCLIOffloadFreesAfterTheAdviceForLostPackedFiles(t *testing.T) {
	f := newLookFixture(t, "encrypted", "pics")
	f.backUp("pics", lookFiles)
	f.run("verify", "usb")
	back := f.takeStoredFiles()
	if out := f.run("offload", "pics", "."); !strings.Contains(out, "run `squirrel verify usb` again") {
		t.Errorf("the refusal says no second verify:\n%s", out)
	}
	f.fails("verify", "usb")
	back()
	f.run("verify", "usb")

	out := f.run("offload", "pics", ".")
	f.requireFreed(lookFiles, out)
}

// dateProofsAhead puts the verification time of every destination vector a year
// into the future, as a clock that ran ahead would have written it.
func (f *lookFixture) dateProofsAhead() {
	f.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "index.db"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ahead := time.Now().AddDate(1, 0, 0).UnixNano()
	if _, err := db.Exec(`UPDATE destination_run_ids SET verified_at_ns = ?`, ahead); err != nil {
		f.t.Fatal(err)
	}
}

// TestCLIOffloadKeepsFilesProvenAheadOfTheClock: under an age limit, a proof
// dated in the future frees nothing, and the verify the refusal names writes the
// present time over it.
func TestCLIOffloadKeepsFilesProvenAheadOfTheClock(t *testing.T) {
	forEachLookLayout(t, func(t *testing.T, f *lookFixture) {
		config, err := os.ReadFile(f.config)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, f.config, string(config)+"offload_max_evidence_age = \"720h\"\n")
		f.dateProofsAhead()

		out := f.run("offload", "pics", ".")
		f.requireKept("pics", lookFiles, out)
		if !strings.Contains(out, "ahead of this machine's clock") || !strings.Contains(out, "a verify pass over usb") {
			t.Errorf("the refusal names no clock or no verify:\n%s", out)
		}

		f.run("verify", "usb")
		f.requireFreed(lookFiles, f.run("offload", "pics", "."))
	})
}

func TestCLIOffloadKeepsFilesWithoutTheRightDisk(t *testing.T) {
	for name, replace := range map[string]func(*lookFixture){
		"erased": func(f *lookFixture) { f.putAside() },
		"no root": func(f *lookFixture) {
			f.move(f.root, f.root+".away")
		},
		"another folder": func(f *lookFixture) {
			f.putAside()
			f.markAs("pics", "music")
		},
		"marker missing": func(f *lookFixture) {
			f.move(filepath.Join(f.held("pics"), volmark.MarkerName), filepath.Join(f.dir, "marker"))
		},
		"marker of another folder": func(f *lookFixture) { f.markAs("pics", "music") },
	} {
		t.Run(name, func(t *testing.T) {
			forEachLookLayout(t, func(t *testing.T, f *lookFixture) {
				replace(f)

				out := f.run("offload", "pics", ".")
				f.requireKept("pics", lookFiles, out)
			})
		})
	}
}

func TestCLIOffloadFreesAtOnceWithTheRightDiskBack(t *testing.T) {
	forEachLookLayout(t, func(t *testing.T, f *lookFixture) {
		back := f.putAside()
		out := f.run("offload", "pics", ".")
		f.requireKept("pics", lookFiles, out)
		back()

		f.requireFreed(lookFiles, f.run("offload", "pics", "."))
	})
}

// TestCLIOffloadKeepsFilesANewRootNeverHeld: the destination keeps its name and
// gets a new, empty root, also once a sync with --init was refused on it.
func TestCLIOffloadKeepsFilesANewRootNeverHeld(t *testing.T) {
	forEachLookLayout(t, func(t *testing.T, f *lookFixture) {
		fresh := filepath.Join(f.dir, "new-disk")
		if err := os.Mkdir(fresh, 0o755); err != nil {
			t.Fatal(err)
		}
		f.pointAt(fresh)
		f.requireKept("pics", lookFiles, f.run("offload", "pics", "."))

		f.fails("sync", "pics", "--init")
		f.requireKept("pics", lookFiles, f.run("offload", "pics", "."))
	})
}

// TestCLIOffloadKeepsFilesOfAFolderAfterAnotherStartedTheRootOver: two folders
// share a root, which is replaced by an empty one, and the other folder syncs
// there first.
func TestCLIOffloadKeepsFilesOfAFolderAfterAnotherStartedTheRootOver(t *testing.T) {
	docs := map[string]string{"notes.txt": "only on the old disk"}
	pics := map[string]string{"cat.txt": "a cat"}
	for _, layout := range lookLayouts {
		t.Run("new folder/"+layout, func(t *testing.T) {
			f := newLookFixture(t, layout, "docs", "pics")
			f.backUp("docs", docs)
			f.run("verify", "usb")
			f.putAside()
			f.backUp("pics", pics)

			f.requireKept("docs", docs, f.run("offload", "docs", "."))
		})
		t.Run("after a reset/"+layout, func(t *testing.T) {
			f := newLookFixture(t, layout, "docs", "pics")
			f.backUp("docs", docs)
			f.backUp("pics", pics)
			f.run("destination", "reset", "usb", "--yes")
			f.putAside()
			f.run("sync", "docs", "--init")
			f.putAside()
			f.run("sync", "pics", "--init")

			f.requireKept("docs", docs, f.run("offload", "docs", "."))
		})
	}
}

// requireNoSecondCopy runs offload and fails unless it keeps the files of pics
// and says that the destination is no second copy.
func (f *lookFixture) requireNoSecondCopy(files map[string]string) {
	f.t.Helper()
	out := f.run("offload", "pics", ".")
	f.requireKept("pics", files, out)
	if !strings.Contains(out, "no second copy") {
		f.t.Errorf("the refusal does not say why:\n%s", out)
	}
}

// TestCLIOffloadKeepsFilesOfAMirrorThatIsTheFolder: the root now lies where the
// mirror's directory is the folder itself, with its marker and its files.
func TestCLIOffloadKeepsFilesOfAMirrorThatIsTheFolder(t *testing.T) {
	for name, move := range map[string]func(*lookFixture){
		"root changed": func(f *lookFixture) { f.pointAt(f.dir) },
		"root is a symlink": func(f *lookFixture) {
			f.move(f.root, f.root+".away")
			if err := os.Symlink(f.dir, f.root); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLookFixture(t, "mirror", "pics")
			f.backUp("pics", lookFiles)
			f.run("verify", "usb")
			move(f)

			f.requireNoSecondCopy(lookFiles)
		})
	}
}

func TestCLIOffloadKeepsFilesOfADestinationInsideTheFolder(t *testing.T) {
	for _, layout := range lookLayouts {
		t.Run(layout, func(t *testing.T) {
			f := newLookFixture(t, layout, "pics")
			f.pointAt(filepath.Join(f.folder("pics"), "backup"))
			f.backUp("pics", lookFiles)
			f.run("verify", "usb")

			f.requireNoSecondCopy(lookFiles)
		})
	}
}

// TestCLIOffloadKeepsAFileThatIsTheCopyOfAnotherFolder: pics lies inside the
// mirror of docs, so a copy that docs has there is the very file of pics.
func TestCLIOffloadKeepsAFileThatIsTheCopyOfAnotherFolder(t *testing.T) {
	f := newLookFixture(t, "mirror", "docs", "pics")
	if err := os.Mkdir(filepath.Join(f.folder("docs"), "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.backUp("docs", map[string]string{"sub/x.txt": "one content in two folders"})
	inside := filepath.Join(f.root, "docs", "sub")
	config, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, f.config, strings.Replace(string(config), strconv.Quote(f.folder("pics")), strconv.Quote(inside), 1))
	f.run("index", "pics")
	f.run("sync", "pics", "--init")
	f.run("verify", "usb")
	if err := os.Remove(filepath.Join(f.root, "pics", "x.txt")); err != nil {
		t.Fatal(err)
	}

	out := f.run("offload", "pics", ".")
	if _, err := os.Stat(filepath.Join(inside, "x.txt")); err != nil {
		t.Errorf("offload freed the copy that docs has: %v\n%s", err, out)
	}
	if !strings.Contains(out, "no second copy") {
		t.Errorf("the refusal does not say why:\n%s", out)
	}
}

// TestCLIOffloadFreesAFolderBelowTheRoot: the folder lies under the root of the
// destination, beside what the destination holds for it.
func TestCLIOffloadFreesAFolderBelowTheRoot(t *testing.T) {
	f := newLookFixture(t, "mirror", "pics")
	f.below = "deep"
	if err := os.MkdirAll(f.folder("pics"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.pointAt(f.dir)
	f.backUp("pics", lookFiles)
	f.run("verify", "usb")

	f.requireFreed(lookFiles, f.run("offload", "pics", "."))
}

// mirrorLostBeforeASync is a mirror that lost every copy, followed by a sync
// that finds everything already correct. One file was freed before, so its copy
// was the only one.
func mirrorLostBeforeASync(t *testing.T) (*lookFixture, map[string]string) {
	t.Helper()
	f := newLookFixture(t, "mirror", "pics")
	f.backUp("pics", map[string]string{"freed.txt": "the only copy"})
	f.run("offload", "pics", "freed.txt")
	others := map[string]string{"a.txt": "alpha", "b.txt": "beta"}
	f.backUp("pics", others)
	f.takeStoredFiles()
	if out := f.run("sync", "pics"); !strings.Contains(out, "already_correct=") {
		t.Fatalf("sync looked at the files:\n%s", out)
	}
	return f, others
}

func TestCLIOffloadKeepsFilesAMirrorLostBeforeASync(t *testing.T) {
	f, others := mirrorLostBeforeASync(t)

	f.requireKept("pics", others, f.run("offload", "pics", "."))
}

// TestCLIVerifyAfterASyncThatLookedAtNoFile: the next verify raises the alarm
// for the only copy, and a sync sends the others again.
func TestCLIVerifyAfterASyncThatLookedAtNoFile(t *testing.T) {
	f, others := mirrorLostBeforeASync(t)

	f.fails("verify", "usb")
	if out := f.fails("status"); !strings.Contains(out, "[red]") {
		t.Errorf("status after the verify:\n%s", out)
	}
	f.run("sync", "pics")
	for name := range others {
		if _, err := os.Stat(filepath.Join(f.root, "pics", name)); err != nil {
			t.Errorf("%s was not sent again: %v", name, err)
		}
	}
}

// TestCLIOffloadWritesAMissingMarkerAsTold: the files are there and the marker
// is gone, and the sync that the refusal names makes offload free them.
func TestCLIOffloadWritesAMissingMarkerAsTold(t *testing.T) {
	forEachLookLayout(t, func(t *testing.T, f *lookFixture) {
		if err := os.Remove(filepath.Join(f.held("pics"), volmark.MarkerName)); err != nil {
			t.Fatal(err)
		}
		out := f.run("offload", "pics", ".")
		f.requireKept("pics", lookFiles, out)
		if !strings.Contains(out, "`squirrel sync pics --to usb --init` writes it again") {
			t.Fatalf("the refusal names no sync:\n%s", out)
		}
		f.run("sync", "pics", "--to", "usb", "--init")

		f.requireFreed(lookFiles, f.run("offload", "pics", "."))
	})
}

// TestCLIOffloadTrustsTheLastSyncWhenTold: the flag frees without the disk, and
// names what nobody looked at before the first file goes.
func TestCLIOffloadTrustsTheLastSyncWhenTold(t *testing.T) {
	forEachLookLayout(t, func(t *testing.T, f *lookFixture) {
		f.move(f.root, f.root+".away")

		for _, args := range [][]string{{"--dry-run"}, nil} {
			out := f.run(append([]string{"offload", "pics", ".", "--dangerously-trust-last-sync"}, args...)...)
			warned, freed := strings.Index(out, "usb: last synced "), strings.Index(out, "a.txt")
			if warned < 0 || freed < warned || strings.Count(out, "deletes the last copy") != 1 {
				t.Errorf("want the warning once, before the files:\n%s", out)
			}
		}
		f.requireFreed(lookFiles, "")
	})
}
