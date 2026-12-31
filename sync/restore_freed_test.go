package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

const otherFilm, renamedFilm = "films/other.mov", "films/renamed.mov"

// restoreSource gives a machine something to restore from, which holds the folder
// as it is now, and returns its name and the restore from it.
type restoreSource func(t *testing.T, m *machine) (string, func(t *testing.T, paths ...string) Report)

var restoreSources = map[string]restoreSource{
	"the hub": func(t *testing.T, m *machine) (string, func(*testing.T, ...string) Report) {
		return "hub", func(t *testing.T, paths ...string) Report {
			t.Helper()
			rep, err := m.restores(t, RestoreOptions{}, paths...)
			if err != nil {
				t.Fatalf("restore: %v", err)
			}
			return rep
		}
	},
	"a mirror":             pushedTo("format = \"mirror\"\n"),
	"a packed destination": pushedTo("format = \"encrypted\"\n"),
}

func pushedTo(format string) restoreSource {
	return func(t *testing.T, m *machine) (string, func(*testing.T, ...string) Report) {
		t.Helper()
		dest := m.destination(t, format)
		if rep, err := RunPair(context.Background(), m.store, Pair{Volume: m.vol, Destination: dest}, Options{}); err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push = %+v, %v", rep, err)
		}
		return dest.Name, func(t *testing.T, paths ...string) Report {
			t.Helper()
			rep, err := Restore(context.Background(), m.store, m.vol, dest, RestoreOptions{InPlace: true, Paths: paths})
			if err != nil {
				t.Fatalf("restore: %v", err)
			}
			return rep
		}
	}
}

// destination is a new local destination for the machine's folder.
func (m *machine) destination(t *testing.T, format string) *config.Destination {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	body := fmt.Sprintf("[destinations.usb]\ntype = \"local\"\nroot = %q\n%s\n[volumes.pics]\npath = %q\nsync_to = [\"usb\"]\n",
		filepath.Join(dir, "usb"), format, m.vol.Path)
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestKey(t, cfgPath)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	dest := cfg.Destinations["usb"]
	if err := os.MkdirAll(dest.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	root := newDestinationRoot(m.store, dest, "pics")
	defer root.close()
	if err := root.ensureMarker(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	return dest
}

var elsewhere = map[string]func(t *testing.T, desktop *machine){
	"deleted": func(t *testing.T, desktop *machine) { desktop.remove(t, copiedFilm) },
	"renamed": func(t *testing.T, desktop *machine) {
		if err := os.Rename(desktop.path(copiedFilm), desktop.path(renamedFilm)); err != nil {
			t.Fatal(err)
		}
	},
}

// TestARestoreLeavesOutAFreedFileDeletedElsewhere: the laptop offloaded the film,
// and has heard that the desktop deleted or renamed it since. A restore of the
// whole folder, or of the film's folder, leaves it out, says so and ends. Named,
// the film comes back, and every machine has it again.
func TestARestoreLeavesOutAFreedFileDeletedElsewhere(t *testing.T) {
	for sourceName, source := range restoreSources {
		for change, changes := range elsewhere {
			for _, paths := range [][]string{nil, {"films"}} {
				t.Run(fmt.Sprintf("from %s, %s, %v", sourceName, change, paths), func(t *testing.T) {
					f, laptop, desktop := withFilmAndSong(t)
					laptop.write(t, otherFilm, "another film")
					laptop.syncs(t)
					desktop.syncs(t)
					from, restore := source(t, laptop)
					laptop.frees(t, copiedFilm)
					changes(t, desktop)
					desktop.syncs(t)
					laptop.index(t)
					laptop.sync(t, Options{})

					rep := restore(t, paths...)

					laptop.requireNothing(t, copiedFilm)
					requireWarningOf(t, rep, fmt.Sprintf("`squirrel restore pics <file> --from %s`", from))
					requireWarningOf(t, rep, "its old name would add a second copy")
					if waits, err := volmark.UnfinishedRestore(laptop.vol.Path); err != nil || waits != "" || rep.UnfinishedRestore != "" {
						t.Errorf("the folder waits for %q (%v)", waits, err)
					}
					for range 2 {
						laptop.index(t)
						laptop.sync(t, Options{})
						desktop.syncs(t)
					}
					laptop.requireNothing(t, copiedFilm)
					desktop.requireNothing(t, copiedFilm)

					restore(t, copiedFilm)
					laptop.index(t)
					laptop.sync(t, Options{})
					desktop.syncs(t)
					for _, m := range []*machine{laptop, f.hub, desktop} {
						if got := m.visible(t)[copiedFilm]; got != "a film" {
							t.Errorf("%s of %s = %q, want it back by its name", copiedFilm, filepath.Base(m.store.Path()), got)
						}
					}
				})
			}
		}
	}
}

func requireWarningOf(t *testing.T, rep Report, want string) {
	t.Helper()
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), want) {
		t.Errorf("warnings = %q, want one with %s", rep.Warnings, want)
	}
}

// TestARestoreFromAMachineTakesAFreedFileThatIsBackThere: the laptop heard that
// the film was deleted, and not yet that the desktop put it back.
func TestARestoreFromAMachineTakesAFreedFileThatIsBackThere(t *testing.T) {
	_, laptop, desktop := withFilmAndSong(t)
	laptop.frees(t, copiedFilm)
	desktop.remove(t, copiedFilm)
	desktop.syncs(t)
	laptop.syncs(t)
	desktop.write(t, copiedFilm, "a film")
	desktop.syncs(t)

	if _, err := laptop.restores(t, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}

	if got := laptop.visible(t)[copiedFilm]; got != "a film" {
		t.Errorf("the film = %q, want it, as the hub has it", got)
	}
}

// TestARestoreFromASecondHubLeavesOutAFreedFileDeletedElsewhere: that hub never
// heard of the deletion, and still lists the film.
func TestARestoreFromASecondHubLeavesOutAFreedFileDeletedElsewhere(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	further := newFleetOf(t, "further")
	onFurther := &machine{fleet: further, store: laptop.store, vol: laptop.vol}
	onFurther.syncs(t)
	laptop.frees(t, copiedFilm)
	desktop.remove(t, copiedFilm)
	desktop.syncs(t)
	laptop.syncs(t)
	onFurther.syncs(t)

	rep, err := onFurther.restores(t, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}

	laptop.requireNothing(t, copiedFilm)
	requireWarningOf(t, rep, "`squirrel restore pics <file> --from further`")
	if len(rep.Warnings) != 1 {
		t.Errorf("warnings = %q, want only the one of the file left out", rep.Warnings)
	}
	for range 2 {
		laptop.syncs(t)
		onFurther.syncs(t)
		desktop.syncs(t)
	}
	for _, m := range []*machine{laptop, f.hub, desktop} {
		m.requireNothing(t, copiedFilm)
	}
}

// TestARenamedFreedFileComesBackByItsNewName, from the hub, and every machine has
// it at that name alone.
func TestARenamedFreedFileComesBackByItsNewName(t *testing.T) {
	f, laptop, desktop := withFilmAndSong(t)
	laptop.frees(t, copiedFilm)
	elsewhere["renamed"](t, desktop)
	desktop.syncs(t)
	laptop.index(t)
	laptop.sync(t, Options{})

	if _, err := laptop.restores(t, RestoreOptions{}, renamedFilm); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.restores(t, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		laptop.syncs(t)
		desktop.syncs(t)
	}

	want := map[string]string{"plan.txt": "plan", copiedSong: "a song", renamedFilm: "a film"}
	requireEverywhere(t, want, laptop, f.hub, desktop)
}

// TestARestoreFromAMachineKeepsAFreedFileWrittenAnewThere: the desktop deleted the
// film, which the laptop heard of, and then saved another one under its name.
func TestARestoreFromAMachineKeepsAFreedFileWrittenAnewThere(t *testing.T) {
	_, laptop, desktop := withFilmAndSong(t)
	laptop.frees(t, copiedFilm)
	desktop.remove(t, copiedFilm)
	desktop.syncs(t)
	laptop.syncs(t)
	desktop.write(t, copiedFilm, "a new film")
	desktop.syncs(t)

	if _, err := laptop.restores(t, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		laptop.index(t)
		laptop.sync(t, Options{})
	}

	if got := laptop.visible(t)[copiedFilm]; got != "a new film" {
		t.Errorf("the film = %q, want the new one", got)
	}
}

// TestADeletionOfAFreedFileIsHeardAfterTheIndexForgot: the laptop's index lost what
// was agreed, as after a killed offload, before the desktop deleted the film.
func TestADeletionOfAFreedFileIsHeardAfterTheIndexForgot(t *testing.T) {
	_, laptop, desktop := withFilmAndSong(t)
	laptop.frees(t, copiedFilm)
	laptop.forgets(t)
	desktop.remove(t, copiedFilm)
	desktop.syncs(t)
	laptop.syncs(t)

	if _, err := laptop.restores(t, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}

	laptop.requireNothing(t, copiedFilm)
}

// TestARestoreBringsAFreedFileOfWhichOnlyAnotherVersionWasDeleted: the laptop pushed
// its own film to a mirror alone and offloaded it. What was deleted at that path,
// before or after that, is an earlier film.
func TestARestoreBringsAFreedFileOfWhichOnlyAnotherVersionWasDeleted(t *testing.T) {
	const own = "a film which only the mirror has"
	freesOwn := func(t *testing.T, laptop *machine) *config.Destination {
		laptop.adds(t, copiedFilm, own)
		dest := laptop.destination(t, "format = \"mirror\"\n")
		if rep, err := RunPair(t.Context(), laptop.store, Pair{Volume: laptop.vol, Destination: dest}, Options{}); err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push = %+v, %v", rep, err)
		}
		rep, err := offload.Offload(t.Context(), laptop.store, laptop.vol.Path, offload.Options{
			Name: "pics", Paths: []string{copiedFilm}, Require: []string{dest.Name},
			RequireDests: declared(dest), Looks: looking(declared(dest), laptop.vol.Path),
		})
		if err != nil || rep.Offloaded != 1 {
			t.Fatalf("offload = %+v, %v", rep, err)
		}
		return dest
	}
	cases := map[string]func(t *testing.T, laptop, desktop *machine) *config.Destination{
		"before": func(t *testing.T, laptop, _ *machine) *config.Destination {
			laptop.remove(t, copiedFilm)
			laptop.syncs(t)
			return freesOwn(t, laptop)
		},
		"after": func(t *testing.T, laptop, desktop *machine) *config.Destination {
			dest := freesOwn(t, laptop)
			desktop.remove(t, copiedFilm)
			desktop.syncs(t)
			return dest
		},
		"after, with nothing agreed": func(t *testing.T, laptop, desktop *machine) *config.Destination {
			dest := freesOwn(t, laptop)
			laptop.forgets(t)
			desktop.remove(t, copiedFilm)
			desktop.syncs(t)
			return dest
		},
	}
	for name, bring := range cases {
		t.Run(name, func(t *testing.T) {
			_, laptop, desktop := withFilmAndSong(t)
			dest := bring(t, laptop, desktop)
			laptop.sync(t, Options{})

			if _, err := Restore(t.Context(), laptop.store, laptop.vol, dest, RestoreOptions{InPlace: true}); err != nil {
				t.Fatal(err)
			}

			if got := laptop.visible(t)[copiedFilm]; got != own {
				t.Errorf("the film = %q, want the one which nobody deleted", got)
			}
		})
	}
}

// TestAFolderGoneAsAWholeComesBackWithItsFreedFiles by its name, from the hub.
func TestAFolderGoneAsAWholeComesBackWithItsFreedFiles(t *testing.T) {
	_, laptop, desktop := withFilmAndSong(t)
	laptop.frees(t, copiedFilm)
	desktop.remove(t, copiedFilm)
	desktop.syncs(t)
	laptop.syncs(t)

	if _, err := laptop.restores(t, RestoreOptions{}, "films"); err != nil {
		t.Fatal(err)
	}

	if got := laptop.visible(t)[copiedFilm]; got != "a film" {
		t.Errorf("the film = %q, want it back with its folder", got)
	}
}

// TestARestoreOfAFolderWithNothingElseLeavesFreedDeletedFilesOut: all of what the
// index lists was offloaded and deleted elsewhere. A restore from a mirror has
// nothing to bring, and doesn't take the mirror's tree instead.
func TestARestoreOfAFolderWithNothingElseLeavesFreedDeletedFilesOut(t *testing.T) {
	_, laptop, desktop := pair(t)
	_, restore := restoreSources["a mirror"](t, laptop)
	laptop.frees(t, "plan.txt")
	desktop.remove(t, "plan.txt")
	desktop.syncs(t)
	laptop.syncs(t)

	rep := restore(t)

	laptop.requireNothing(t, "plan.txt")
	if rep.Transfer.Transferred != 0 {
		t.Errorf("transferred %d, want none", rep.Transfer.Transferred)
	}
}

// TestASyncRightAfterARestoreKeepsADeletion: the laptop restores a freed film of
// whose deletion it hasn't heard, and syncs before an index run has listed it.
func TestASyncRightAfterARestoreKeepsADeletion(t *testing.T) {
	for sourceName, source := range restoreSources {
		t.Run(sourceName, func(t *testing.T) {
			f, laptop, desktop := withFilmAndSong(t)
			_, restore := source(t, laptop)
			laptop.frees(t, copiedFilm)
			desktop.remove(t, copiedFilm)
			desktop.syncs(t)
			restore(t)

			laptop.sync(t, Options{})
			for range 2 {
				laptop.index(t)
				laptop.sync(t, Options{})
			}
			desktop.syncs(t)

			laptop.requireNothing(t, copiedFilm)
			requireEverywhere(t, map[string]string{"plan.txt": "plan", copiedSong: "a song"}, f.hub, desktop)
		})
	}
}
