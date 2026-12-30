package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// deletedFleet is a fleet on whose laptop the folder trip and the file cat.jpg
// were deleted, which the desktop has heard. plan.txt is still there.
func deletedFleet(t *testing.T) (f *fleet, laptop, desktop *machine) {
	t.Helper()
	f, laptop, desktop = pair(t)
	for rel, body := range map[string]string{"cat.jpg": "a cat", "trip/a.jpg": "from the trip", "trip/day/b.jpg": "a day of it"} {
		laptop.write(t, rel, body)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.remove(t, "cat.jpg")
	if err := os.RemoveAll(laptop.path("trip")); err != nil {
		t.Fatal(err)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	return f, laptop, desktop
}

func (m *machine) restores(t *testing.T, opts RestoreOptions, paths ...string) (Report, error) {
	t.Helper()
	opts.InPlace, opts.Paths = true, paths
	return RestoreFromNode(t.Context(), m.store, m.vol, m.fleet.node, opts)
}

var everyFile = map[string]string{"plan.txt": "plan", "cat.jpg": "a cat", "trip/a.jpg": "from the trip", "trip/day/b.jpg": "a day of it"}

// TestADeletedFileOrFolderComesBackByItsName, on the machine which deleted it, on
// one which had it, and on one set up after the deletion, before or after that
// one's first sync. Every machine then has it again, and keeps it.
func TestADeletedFileOrFolderComesBackByItsName(t *testing.T) {
	for name, restorer := range map[string]func(t *testing.T, f *fleet, laptop, desktop *machine) *machine{
		"the machine that deleted it": func(_ *testing.T, _ *fleet, laptop, _ *machine) *machine { return laptop },
		"another machine that had it": func(_ *testing.T, _ *fleet, _, desktop *machine) *machine { return desktop },
		"a new machine, synced": func(t *testing.T, f *fleet, _, _ *machine) *machine {
			m := newMachine(t, f, "newcomer")
			m.syncs(t)
			return m
		},
		"a new machine, before its first sync": func(t *testing.T, f *fleet, _, _ *machine) *machine {
			m := newMachine(t, f, "newcomer")
			m.adds(t, "own.txt", "own")
			return m
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := deletedFleet(t)
			m := restorer(t, f, laptop, desktop)

			if rep, err := m.restores(t, RestoreOptions{}, "cat.jpg", "trip"); err != nil || len(rep.Warnings) != 0 {
				t.Fatalf("restore = %+v, warnings %q, %v", rep.Transfer, rep.Warnings, err)
			}

			want := map[string]string{}
			for rel, body := range everyFile {
				want[rel] = body
			}
			machines := []*machine{laptop, desktop}
			if m != laptop && m != desktop {
				machines = append(machines, m)
				if m.visible(t)["own.txt"] != "" {
					want["own.txt"] = "own"
				}
			}
			m.index(t)
			m.sync(t, Options{})
			f.settledVisible(t, want, machines...)
			f.settledVisible(t, want, machines...)
		})
	}
}

// settledVisible is settled for machines which keep history.
func (f *fleet) settledVisible(t *testing.T, want map[string]string, machines ...*machine) {
	t.Helper()
	for range 2 {
		for _, m := range machines {
			m.index(t)
			m.sync(t, Options{})
		}
	}
	for _, m := range machines {
		m.syncs(t)
	}
	requireEverywhere(t, want, append(machines, f.hub)...)
}

// TestARestoreBeforeTheMachineHeardOfTheDeletionKeepsTheFile: the machine still
// has it, and its next sync would remove it.
func TestARestoreBeforeTheMachineHeardOfTheDeletionKeepsTheFile(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.remove(t, "cat.jpg")
	laptop.syncs(t)

	rep, err := desktop.restores(t, RestoreOptions{}, "cat.jpg")

	if err != nil || rep.Transfer.Checked != 1 {
		t.Fatalf("restore = %+v, %v, want the file which is there", rep.Transfer, err)
	}
	f.settledVisible(t, map[string]string{"plan.txt": "plan", "cat.jpg": "a cat"}, desktop, laptop)
}

// TestAFolderThatStillExistsKeepsItsDeletedFilesDeleted, and the report counts
// them. A folder of which nothing is left below it comes back by its name.
func TestAFolderThatStillExistsKeepsItsDeletedFilesDeleted(t *testing.T) {
	f, laptop, desktop := deletedFleet(t)
	laptop.write(t, "trip/new.jpg", "new")
	laptop.syncs(t)
	desktop.syncs(t)
	newcomer := newMachine(t, f, "newcomer")
	newcomer.syncs(t)

	for _, m := range []*machine{laptop, newcomer} {
		rep, err := m.restores(t, RestoreOptions{}, "trip")

		if err != nil || rep.Transfer.Transferred != 0 {
			t.Fatalf("restore = %+v, %v, want nothing brought", rep.Transfer, err)
		}
		if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], `hub has 2 deleted file(s)`) || !strings.Contains(rep.Warnings[0], `restore pics "trip/a.jpg" --from hub`) {
			t.Fatalf("warnings = %q", rep.Warnings)
		}
		m.requireNothing(t, "trip/a.jpg")
	}

	if rep, err := newcomer.restores(t, RestoreOptions{}, "trip/day"); err != nil || rep.Transfer.Transferred != 1 {
		t.Fatalf("restore = %+v, %v, want the folder that is gone", rep.Transfer, err)
	}
	want := map[string]string{"plan.txt": "plan", "trip/new.jpg": "new", "trip/day/b.jpg": "a day of it"}
	newcomer.index(t)
	newcomer.sync(t, Options{})
	f.settledVisible(t, want, laptop, desktop, newcomer)
}

// TestARestoreWithoutANameBringsNoDeletedFile.
func TestARestoreWithoutANameBringsNoDeletedFile(t *testing.T) {
	for _, paths := range [][]string{nil, {"."}} {
		_, laptop, _ := deletedFleet(t)

		rep, err := laptop.restores(t, RestoreOptions{}, paths...)

		if err != nil || rep.Transfer.Transferred != 0 || len(rep.Warnings) != 0 {
			t.Fatalf("restore of %q = %+v, %q, %v", paths, rep.Transfer, rep.Warnings, err)
		}
		for _, rel := range []string{"cat.jpg", "trip"} {
			laptop.requireNothing(t, rel)
		}
	}
}

// TestADeletedFileWhoseCopyOnTheHubIsBadIsNotPlaced, whether the copy is damaged
// or gone, before and after the hub's index has seen it.
func TestADeletedFileWhoseCopyOnTheHubIsBadIsNotPlaced(t *testing.T) {
	for name, c := range map[string]struct {
		spoil func(t *testing.T, hub *machine, rel string)
		why   string
	}{
		"damaged": {func(t *testing.T, hub *machine, rel string) { hub.write(t, rel, "longer than a cat") }, "cat.jpg"},
		"gone":    {func(t *testing.T, hub *machine, rel string) { hub.remove(t, rel) }, "cat.jpg"},
		"gone, and the hub has indexed": {func(t *testing.T, hub *machine, rel string) {
			hub.remove(t, rel)
			hub.index(t)
		}, "no file with this content"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _ := deletedFleet(t)
			c.spoil(t, f.hub, f.hub.historyOf(t, "cat.jpg"))
			newcomer := newMachine(t, f, "newcomer")
			newcomer.syncs(t)

			rep, err := newcomer.restores(t, RestoreOptions{}, "cat.jpg")

			if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, c.why) {
				t.Fatalf("restore = %+v, %v, want cat.jpg failed with %q", rep.Transfer, err, c.why)
			}
			newcomer.requireNothing(t, "cat.jpg")
		})
	}
}

// historyOf is where the history of the machine has rel, from its folder.
func (m *machine) historyOf(t *testing.T, rel string) string {
	t.Helper()
	for at := range m.files(t) {
		if strings.HasPrefix(at, HistoryDirName+"/") && filepath.Base(at) == rel {
			return at
		}
	}
	t.Fatalf("no %s in the history", rel)
	return ""
}

// TestARestoreBesideTheFolderRecordsNothing: after a dry run, or a restore into
// another directory, a new machine knows nothing of the file being put back, and
// the same file added to its folder is removed.
func TestARestoreBesideTheFolderRecordsNothing(t *testing.T) {
	f, laptop, desktop := deletedFleet(t)
	newcomer := newMachine(t, f, "newcomer")
	newcomer.adds(t, "own.txt", "own")
	for _, opts := range []RestoreOptions{{DryRun: true}, {ToPath: t.TempDir()}} {
		if rep, err := newcomer.restores(t, opts, "cat.jpg"); err != nil || rep.Transfer.Transferred != 1 {
			t.Fatalf("restore with %+v = %+v, %v", opts, rep.Transfer, err)
		}
	}
	newcomer.adds(t, "cat.jpg", "a cat")

	newcomer.sync(t, Options{})

	newcomer.requireNothing(t, "cat.jpg")
	f.settledVisible(t, map[string]string{"plan.txt": "plan", "own.txt": "own"}, laptop, desktop, newcomer)
}

// TestARestoreWithAnOlderIndexBringsNoDeletedFile: the next sync would forget that
// the file is back, and delete it. After that sync the restore works.
func TestARestoreWithAnOlderIndexBringsNoDeletedFile(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "cat.jpg", "a cat")
	desktop.syncs(t)
	laptop.syncs(t)
	laptop.remove(t, "cat.jpg")
	laptop.syncs(t)
	again := newMachine(t, f, "desktop")
	again.adds(t, "own.txt", "own")

	rep, err := again.restores(t, RestoreOptions{}, "cat.jpg")

	if err == nil || len(rep.Transfer.FailedFiles) != 1 || !strings.Contains(rep.Transfer.FailedFiles[0].Message, "Run `squirrel sync pics` first") {
		t.Fatalf("restore = %+v, %v, want it refused", rep.Transfer, err)
	}
	again.requireNothing(t, "cat.jpg")
}

// TestAFolderWhoseDeletionsWaitComesBackByItsName, also where other files of it
// are still there, in the version which the hub has now. A file which the hub
// never had isn't asked for, and a log beside a database, which SQLite removes
// when it closes, comes back by its own name alone.
func TestAFolderWhoseDeletionsWaitComesBackByItsName(t *testing.T) {
	trip := map[string]string{"trip/a.jpg": "from the trip", "trip/day/b.jpg": "a day of it", "trip/kept.jpg": "kept"}
	f, laptop, _ := pair(t)
	for rel, body := range trip {
		laptop.write(t, rel, body)
	}
	laptop.syncs(t)
	f.hub.adds(t, "trip/notes.db-wal", "of an older state")
	laptop.adds(t, "trip/notes.db-wal", "of an older state")
	laptop.adds(t, "trip/never-sent.jpg", "only here")
	for _, rel := range []string{"trip/a.jpg", "trip/day/b.jpg", "trip/notes.db-wal", "trip/never-sent.jpg"} {
		laptop.remove(t, rel)
	}
	laptop.index(t)
	f.hub.adds(t, "trip/day/b.jpg", "edited on the hub")

	rep, err := laptop.restores(t, RestoreOptions{}, "trip")

	if err != nil || rep.Transfer.Transferred != 2 || len(rep.Warnings) != 0 {
		t.Fatalf("restore = %+v, warnings %q, %v, want the two which are gone", rep.Transfer, rep.Warnings, err)
	}
	want := map[string]string{"plan.txt": "plan"}
	for rel, body := range trip {
		want[rel] = body
	}
	want["trip/day/b.jpg"] = "edited on the hub"
	laptop.requireFiles(t, want)
}

// TestARestoreWithoutANameSaysWhatIsMissing and how to bring it back. The "." of
// the whole folder is no name.
func TestARestoreWithoutANameSaysWhatIsMissing(t *testing.T) {
	_, laptop, _ := pair(t)
	laptop.write(t, "trip/a.jpg", "from the trip")
	laptop.write(t, "trip/b.jpg", "more of it")
	laptop.syncs(t)
	laptop.remove(t, "trip/a.jpg")
	laptop.remove(t, "trip/b.jpg")
	laptop.index(t)

	for _, paths := range [][]string{nil, {"."}} {
		rep, err := laptop.restores(t, RestoreOptions{}, paths...)

		if err != nil || len(rep.Warnings) != 1 {
			t.Fatalf("restore of %q = %+v, warnings %q, %v, want one warning", paths, rep.Transfer, rep.Warnings, err)
		}
		for _, want := range []string{`2 file(s)`, "file(s) as missing", "leaves them out", "`squirrel restore pics <path> --from hub`"} {
			if !strings.Contains(rep.Warnings[0], want) {
				t.Errorf("warning = %q, want %q in it", rep.Warnings[0], want)
			}
		}
		laptop.requireNothing(t, "trip/a.jpg")
	}
}
