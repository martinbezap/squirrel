package sync

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// requireInHistory requires that the machine's history has a file for rel with body.
func (m *machine) requireInHistory(t *testing.T, rel, body string) {
	t.Helper()
	files := m.files(t)
	for at, got := range files {
		if strings.HasPrefix(at, HistoryDirName+"/") && strings.HasSuffix(at, "/"+rel) && got == body {
			return
		}
	}
	t.Errorf("no %s with %q in the history: %q", rel, body, files)
}

// settled lets each machine scan and sync twice, and requires that everyone then has
// exactly want.
func (f *fleet) settled(t *testing.T, want map[string]string, machines ...*machine) {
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

func (m *machine) requireNothing(t *testing.T, rel string) {
	t.Helper()
	if _, err := os.Lstat(m.path(rel)); !os.IsNotExist(err) {
		t.Errorf("%s: %v, want nothing there", rel, err)
	}
}

// TestADeletionReachesEveryMachine: the file leaves every machine, and the hub's
// history keeps it. A folder that this leaves empty goes too.
func TestADeletionReachesEveryMachine(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "trips/2026/cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.remove(t, "trips/2026/cat.jpg")

	if rep := laptop.syncs(t); !slices.Equal(rep.Deletions.Sent, []string{"trips/2026/cat.jpg"}) {
		t.Errorf("deletions = %+v, want cat.jpg sent", rep.Deletions)
	}
	if rep := desktop.syncs(t); !slices.Equal(rep.Fetch.Removed, []string{"trips/2026/cat.jpg"}) || stays(rep) != "" {
		t.Errorf("fetch = %+v, want cat.jpg removed", rep.Fetch)
	}

	desktop.requireFiles(t, map[string]string{"plan.txt": "plan"})
	f.hub.requireInHistory(t, "trips/2026/cat.jpg", "a cat")
	desktop.requireNothing(t, "trips")
	f.hub.requireNothing(t, "trips")
	f.settled(t, map[string]string{"plan.txt": "plan"}, laptop, desktop)
	for _, m := range []*machine{laptop, desktop} {
		if rep := m.syncs(t); len(rep.Deletions.Sent)+len(rep.Fetch.Removed) != 0 {
			t.Errorf("a later sync sent %q and removed %q", rep.Deletions.Sent, rep.Fetch.Removed)
		}
	}
	newcomer := newMachine(t, f, "newcomer")
	newcomer.syncs(t)
	newcomer.requireFiles(t, map[string]string{"plan.txt": "plan"})
}

// TestARenameReachesEveryMachine, of a file and of a folder, also where only the case
// of a name changes. The hub makes the new file from the one it moved away.
func TestARenameReachesEveryMachine(t *testing.T) {
	for name, c := range map[string]struct {
		from, to string
		want     map[string]string
	}{
		"a file":                    {"cat.jpg", "kitten.jpg", map[string]string{"kitten.jpg": "a cat", "trips/a": "a trip", "trips/b": "another"}},
		"a folder":                  {"trips", "travels", map[string]string{"cat.jpg": "a cat", "travels/a": "a trip", "travels/b": "another"}},
		"a file in another case":    {"cat.jpg", "Cat.jpg", map[string]string{"Cat.jpg": "a cat", "trips/a": "a trip", "trips/b": "another"}},
		"a folder in another case":  {"trips", "Trips", map[string]string{"cat.jpg": "a cat", "Trips/a": "a trip", "Trips/b": "another"}},
		"a file with a folder name": {"cat.jpg", "cats/cat.jpg", map[string]string{"cats/cat.jpg": "a cat", "trips/a": "a trip", "trips/b": "another"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.remove(t, "plan.txt")
			for rel, body := range map[string]string{"cat.jpg": "a cat", "trips/a": "a trip", "trips/b": "another"} {
				laptop.write(t, rel, body)
			}
			laptop.syncs(t)
			desktop.syncs(t)
			if err := os.MkdirAll(path.Dir(laptop.path(c.to)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(laptop.path(c.from), laptop.path(c.to)); err != nil {
				t.Fatal(err)
			}

			if rep := laptop.syncs(t); rep.Transfer.Transferred != 0 {
				t.Errorf("the rename uploaded %d files", rep.Transfer.Transferred)
			}
			desktop.syncs(t)

			requireEverywhere(t, c.want, f.hub, laptop, desktop)
		})
	}
}

// TestAFileBecomesAFolderEverywhere.
func TestAFileBecomesAFolderEverywhere(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.remove(t, "plan.txt")
	laptop.write(t, "plan.txt/part one", "one")

	laptop.syncs(t)
	desktop.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt/part one": "one"}, f.hub, laptop, desktop)
	f.hub.requireInHistory(t, "plan.txt", "plan")
}

// TestADeletionBesideAnEdit: the edit wins, whoever is first.
func TestADeletionBesideAnEdit(t *testing.T) {
	for name, deletesFirst := range map[string]bool{"the deletion comes first": true, "the edit comes first": false} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.remove(t, "plan.txt")
			desktop.write(t, "plan.txt", "plan, edited")
			machines := []*machine{desktop, laptop}
			if deletesFirst {
				slices.Reverse(machines)
			}

			f.settled(t, map[string]string{"plan.txt": "plan, edited"}, machines...)
		})
	}
}

// TestAnEditToAContentTheHubHasIsNoOldCopy: the edited file stays, although the hub
// has its content under another name.
func TestAnEditToAContentTheHubHasIsNoOldCopy(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "list.txt", "list")
	laptop.syncs(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)
	desktop.write(t, "plan.txt", "list")

	f.settled(t, map[string]string{"plan.txt": "list", "list.txt": "list"}, desktop, laptop)
}

// TestNoHubDeletesAnIgnoredName, or a file outside the folder.
func TestNoHubDeletesAnIgnoredName(t *testing.T) {
	f, laptop, _ := pair(t)
	laptop.adds(t, ".DS_Store", "a view")
	f.hub.adds(t, ".DS_Store", "a view")
	outside := filepath.Join(filepath.Dir(laptop.vol.Path), "outside.txt")
	if err := os.WriteFile(outside, []byte("plan"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.intercept = f.changeFiles(t, func(resp *syncproto.FilesResponse) {
		resp.Deleted = append(resp.Deleted,
			syncproto.DeletedFile{Path: ".DS_Store", Blake3Hex: blake3Hex("a view")},
			syncproto.DeletedFile{Path: "../outside.txt", Blake3Hex: blake3Hex("plan")})
	})

	_, _ = SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{})

	laptop.requireFiles(t, map[string]string{".DS_Store": "a view", "plan.txt": "plan"})
	if _, err := os.Lstat(outside); err != nil {
		t.Error(err)
	}
}

// TestADeletedFileIsPutBack: with the same content or another, before or after the
// other machine has heard of the deletion, it reaches everyone again.
func TestADeletedFileIsPutBack(t *testing.T) {
	for name, c := range map[string]struct {
		body    string
		heard   bool
		onOther bool
	}{
		"the same file, before the others heard":  {"plan", false, false},
		"the same file, after the others heard":   {"plan", true, false},
		"the same file on the other machine":      {"plan", true, true},
		"another file, before the others heard":   {"new plan", false, false},
		"another file on the other machine":       {"new plan", true, true},
		"another file, after the others heard it": {"new plan", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.remove(t, "plan.txt")
			laptop.syncs(t)
			if c.heard {
				desktop.syncs(t)
			}
			by := laptop
			if c.onOther {
				by = desktop
			}
			by.write(t, "plan.txt", c.body)
			by.syncs(t)

			f.settled(t, map[string]string{"plan.txt": c.body}, laptop, desktop)
		})
	}
}

// TestAnOldCopyOfADeletedFileGoes: a machine that was off while a file was edited and
// then deleted still has the version before both.
func TestAnOldCopyOfADeletedFileGoes(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "plan.txt", "plan, edited")
	laptop.syncs(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)

	desktop.syncs(t)

	desktop.requireFiles(t, map[string]string{})
	f.settled(t, map[string]string{}, laptop, desktop)
	f.hub.requireInHistory(t, "plan.txt", "plan")
	f.hub.requireInHistory(t, "plan.txt", "plan, edited")
}

// TestAMachineSetUpAgainLosesWhatWasDeleted: it has the old files and no memory.
func TestAMachineSetUpAgainLosesWhatWasDeleted(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.remove(t, "cat.jpg")
	laptop.syncs(t)
	again := newMachine(t, f, "again")
	again.write(t, "cat.jpg", "a cat")
	again.write(t, "plan.txt", "plan")

	again.syncs(t)

	again.requireFiles(t, map[string]string{"plan.txt": "plan"})
	f.settled(t, map[string]string{"plan.txt": "plan"}, laptop, desktop, again)
}

// TestAMachineWithoutTheFileHearsOfItsDeletion: the same file, added there later, is
// put back on purpose.
func TestAMachineWithoutTheFileHearsOfItsDeletion(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	laptop.remove(t, "cat.jpg")
	laptop.write(t, "list.txt", "list")
	laptop.syncs(t)
	desktop.syncs(t)
	desktop.write(t, "cat.jpg", "a cat")

	desktop.syncs(t)

	f.settled(t, map[string]string{"plan.txt": "plan", "list.txt": "list", "cat.jpg": "a cat"}, laptop, desktop)
}

// TestADeletedFileIsRestoredByItsName from the hub's history or from a backup, on the
// machine that deleted it or on another one that had it. Then every machine has it
// again. A restore of the whole folder leaves it out.
func TestADeletedFileIsRestoredByItsName(t *testing.T) {
	backup := &config.Destination{Name: "usb", Type: "local", Format: config.FormatMirror, Root: t.TempDir()}
	for from, restore := range map[string]func(f *fleet, m *machine, opts RestoreOptions) (Report, error){
		"the hub": func(f *fleet, m *machine, opts RestoreOptions) (Report, error) {
			return RestoreFromNode(t.Context(), m.store, m.vol, f.node, opts)
		},
		"a backup": func(_ *fleet, m *machine, opts RestoreOptions) (Report, error) {
			return Restore(t.Context(), m.store, m.vol, backup, opts)
		},
	} {
		for who, onTheOther := range map[string]bool{"the machine that deleted it": false, "another machine": true} {
			t.Run(from+", "+who, func(t *testing.T) {
				f, laptop, desktop := pair(t)
				backup.Root = t.TempDir()
				restorer := laptop
				if onTheOther {
					restorer = desktop
				}
				if _, err := RunPair(t.Context(), restorer.store, Pair{Volume: restorer.vol, Destination: backup}, Options{Init: true}); err != nil {
					t.Fatal(err)
				}
				laptop.remove(t, "plan.txt")
				laptop.write(t, "list.txt", "list")
				laptop.syncs(t)
				desktop.syncs(t)

				if _, err := restore(f, restorer, RestoreOptions{InPlace: true}); err != nil {
					t.Fatal(err)
				}
				restorer.requireNothing(t, "plan.txt")
				if rep, err := restore(f, restorer, RestoreOptions{InPlace: true, Paths: []string{"plan.txt"}}); err != nil || rep.Transfer.Transferred != 1 {
					t.Fatalf("restore = %+v, %v", rep.Transfer, err)
				}

				f.settled(t, map[string]string{"plan.txt": "plan", "list.txt": "list"}, laptop, desktop)
			})
		}
	}
}

// TestTwoMachinesDeleteTheSameFile.
func TestTwoMachinesDeleteTheSameFile(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.remove(t, "plan.txt")
	desktop.remove(t, "plan.txt")

	laptop.syncs(t)
	desktop.syncs(t)

	f.settled(t, map[string]string{}, laptop, desktop)
}

// TestAnOffloadIsNoDeletion, and a deletion elsewhere leaves the offloaded file on
// record. Restored later, the file counts as put back.
func TestAnOffloadIsNoDeletion(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.syncs(t)
	if got := laptop.offloads(t, false, "plan.txt")["plan.txt"]; got != "offloaded" {
		t.Fatalf("offload = %q", got)
	}
	for range 2 {
		if rep := laptop.syncs(t); len(rep.Deletions.Sent) != 0 {
			t.Errorf("sent %q", rep.Deletions.Sent)
		}
		desktop.syncs(t)
	}
	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, f.hub, desktop)

	desktop.remove(t, "plan.txt")
	desktop.syncs(t)
	laptop.syncs(t)
	row, err := laptop.store.GetByPath(t.Context(), laptop.volumeID(t), "plan.txt")
	if err != nil || row.Status != store.StatusOffloaded {
		t.Errorf("the row = %+v, %v, want it offloaded", row, err)
	}

	laptop.write(t, "plan.txt", "plan")
	f.settled(t, map[string]string{"plan.txt": "plan"}, laptop, desktop)
}

// TestAMachineThatReceivesLosesNothing: what is deleted elsewhere goes to its
// history, and what is gone from it comes back.
func TestAMachineThatReceivesLosesNothing(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.receives(t)
	laptop.remove(t, "plan.txt")

	if rep := laptop.syncs(t); len(rep.Deletions.Sent) != 0 || !slices.Equal(rep.Fetch.Taken, []string{"plan.txt"}) {
		t.Errorf("sent %q and took %q, want plan.txt back", rep.Deletions.Sent, rep.Fetch.Taken)
	}
	desktop.remove(t, "plan.txt")
	desktop.syncs(t)
	rep := laptop.syncs(t)

	history := fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, rep.RunID)
	laptop.requireFiles(t, map[string]string{history: "plan"})
	requireEverywhere(t, map[string]string{}, f.hub, laptop, desktop)
}

// TestAFileGoneFromTheHubComesBack from the machine that has it.
func TestAFileGoneFromTheHubComesBack(t *testing.T) {
	f, laptop, desktop := pair(t)
	f.hub.remove(t, "plan.txt")
	f.hub.index(t)

	rep := laptop.syncs(t)

	if got := strings.Join(rep.NodePendingWarnings, "\n"); !strings.Contains(got, "1 missing") {
		t.Errorf("warnings = %q, want the loss", got)
	}
	f.settled(t, map[string]string{"plan.txt": "plan"}, laptop, desktop)
}

// TestADeletionIsNoLossOnTheHub: its full index run warns nobody of the file.
func TestADeletionIsNoLossOnTheHub(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)
	f.hub.index(t)

	if rep := desktop.syncs(t); len(rep.NodePendingWarnings) != 0 {
		t.Errorf("warnings = %q", rep.NodePendingWarnings)
	}
}

// TestADeletionLeavesWhatNoScanHasSeen: an edit of the file, and a file under another
// spelling of its name.
func TestADeletionLeavesWhatNoScanHasSeen(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, m *machine)
		want   map[string]string
	}{
		"an edit": {func(t *testing.T, m *machine) { m.write(t, "plan.txt", "plan, edited") }, map[string]string{"plan.txt": "plan, edited"}},
		"another spelling": {func(t *testing.T, m *machine) {
			if err := os.Rename(m.path("plan.txt"), m.path("Plan.txt")); err != nil {
				t.Fatal(err)
			}
		}, map[string]string{"Plan.txt": "plan"}},
		"a folder behind a link": {func(t *testing.T, m *machine) {
			elsewhere := t.TempDir()
			if err := os.Rename(m.path("trips"), elsewhere+"/trips"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere+"/trips", m.path("trips")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if got, err := os.ReadFile(elsewhere + "/trips/a"); err != nil || string(got) != "a trip" {
					t.Errorf("behind the link: %q, %v", got, err)
				}
			})
		}, map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.write(t, "trips/a", "a trip")
			laptop.syncs(t)
			desktop.syncs(t)
			laptop.remove(t, "plan.txt")
			laptop.remove(t, "trips/a")
			laptop.syncs(t)
			c.change(t, desktop)

			rep := desktop.sync(t, Options{})

			if len(rep.Deletions.Staying) != 1 || len(rep.Fetch.Removed) != 1 {
				t.Errorf("staying %+v, removed %q, want one each", rep.Deletions.Staying, rep.Fetch.Removed)
			}
			f.settled(t, c.want, desktop, laptop)
		})
	}
}

// TestADeletionLeavesTheHubsOwnEdit.
func TestADeletionLeavesTheHubsOwnEdit(t *testing.T) {
	for name, scanned := range map[string]bool{"the hub listed it": true, "the hub hasn't listed it": false} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.remove(t, "plan.txt")
			laptop.index(t)
			f.hub.write(t, "plan.txt", "the hub's plan")
			if scanned {
				f.hub.index(t)
			}

			rep := laptop.sync(t, Options{})

			if len(rep.Deletions.Sent) != 0 {
				t.Errorf("deletions = %+v, want nothing deleted", rep.Deletions)
			}
			f.hub.index(t)
			f.settled(t, map[string]string{"plan.txt": "the hub's plan"}, laptop, desktop)
		})
	}
}

// TestADeletedFileStaysWhereTheHubHasNoCopy: its history was emptied by hand.
func TestADeletedFileStaysWhereTheHubHasNoCopy(t *testing.T) {
	for name, scanned := range map[string]bool{"and has listed that": true, "and hasn't listed that": false} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.remove(t, "plan.txt")
			laptop.syncs(t)
			if err := os.RemoveAll(f.hub.path(HistoryDirName)); err != nil {
				t.Fatal(err)
			}
			if scanned {
				f.hub.index(t)
			}

			desktop.index(t)
			desktop.sync(t, Options{})

			desktop.requireFiles(t, map[string]string{"plan.txt": "plan"})
		})
	}
}

// TestAVersionTheHubLostComesBack: somebody deleted the hub's file by hand, and another
// machine put its own there and deleted that. The hub's history has only the latter, so
// the machine that has the lost version sends it again.
func TestAVersionTheHubLostComesBack(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "the later version")
	desktop.syncs(t)
	f.hub.remove(t, "plan.txt")
	f.hub.index(t)
	laptop.write(t, "plan.txt", "another one")
	laptop.syncs(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)

	f.settled(t, map[string]string{"plan.txt": "the later version"}, desktop, laptop)
}

// TestIgnoredNamesAreNeverDeleted: a .DS_Store that both machines have leaves neither.
func TestIgnoredNamesAreNeverDeleted(t *testing.T) {
	f, laptop, desktop := pair(t)
	for _, m := range []*machine{f.hub, laptop, desktop} {
		m.adds(t, "trips/.DS_Store", "a view")
	}
	laptop.write(t, "trips/a", "a trip")
	laptop.write(t, "trips/b", "another")
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.syncs(t)
	laptop.remove(t, "trips/.DS_Store")
	laptop.remove(t, "trips/a")

	if rep := laptop.syncs(t); !slices.Equal(rep.Deletions.Sent, []string{"trips/a"}) {
		t.Errorf("sent %q, want trips/a alone", rep.Deletions.Sent)
	}
	desktop.syncs(t)

	view := map[string]string{"trips/.DS_Store": "a view", "trips/b": "another", "plan.txt": "plan"}
	requireEverywhere(t, view, f.hub, desktop)
	requireEverywhere(t, map[string]string{"trips/b": "another", "plan.txt": "plan"}, laptop)
}

// TestADeletionReachesTwoHubs, and through a hub that syncs further.
func TestADeletionReachesTwoHubs(t *testing.T) {
	f, laptop, desktop := pair(t)
	further := newFleetOf(t, "archive")
	onArchive := *laptop
	onArchive.fleet = further
	onArchive.syncs(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, further.hub)

	onArchive.syncs(t)

	requireEverywhere(t, map[string]string{}, further.hub, f.hub, laptop)
	further.hub.requireInHistory(t, "plan.txt", "plan")
	f.settled(t, map[string]string{}, laptop, desktop)
}

// TestAHubPassesADeletionOn to the machine that it syncs to itself, although it
// receives syncs.
func TestAHubPassesADeletionOn(t *testing.T) {
	f, laptop, _ := pair(t)
	further := newFleetOf(t, "archive")
	hub := *f.hub
	hub.fleet = further
	hub.syncs(t)
	laptop.remove(t, "plan.txt")
	laptop.syncs(t)

	if rep := hub.syncs(t); !slices.Equal(rep.Deletions.Sent, []string{"plan.txt"}) {
		t.Errorf("deletions = %+v, want plan.txt passed on", rep.Deletions)
	}

	requireEverywhere(t, map[string]string{}, further.hub, f.hub)
	further.hub.requireInHistory(t, "plan.txt", "plan")
}

// TestALostAnswerToADeletion: the hub deleted the file, or never heard. The next sync
// settles it, and a file put back meanwhile stays.
func TestALostAnswerToADeletion(t *testing.T) {
	for name, c := range map[string]struct{ heard, putBack bool }{
		"the hub heard it":                      {true, false},
		"the hub didn't hear it":                {false, false},
		"the hub heard it, and it was put back": {true, true},
		"the hub didn't, and it was put back":   {false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.remove(t, "plan.txt")
			laptop.index(t)
			f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/v1/sync/plan" {
					return false
				}
				if c.heard {
					f.server.ServeHTTP(httptest.NewRecorder(), r)
				}
				http.Error(w, "connection lost", http.StatusBadGateway)
				return true
			}
			if _, err := SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{}); err == nil {
				t.Fatal("the sync ended without an error")
			}
			f.intercept = nil
			want := map[string]string{}
			if c.putBack {
				want["plan.txt"] = "plan"
				laptop.write(t, "plan.txt", "plan")
			}

			f.settled(t, want, laptop, desktop)
		})
	}
}

// TestACutWhileAFileIsRemoved: the file is in the history, and the index still lists
// it. Whatever comes next, the deletion stands.
func TestACutWhileAFileIsRemoved(t *testing.T) {
	for name, scans := range map[string]bool{"then a scan": true, "then a sync": false} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.vol.KeepReplacedFor = time.Hour
			desktop.remove(t, "plan.txt")
			desktop.syncs(t)
			if err := os.MkdirAll(laptop.path(HistoryDirName+"/run-99"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(laptop.path("plan.txt"), laptop.path(HistoryDirName+"/run-99/plan.txt")); err != nil {
				t.Fatal(err)
			}
			if !scans {
				laptop.sync(t, Options{})
			}

			f.settled(t, map[string]string{}, laptop, desktop)

			laptop.requireContent(t, HistoryDirName+"/run-99/plan.txt", "plan")
			laptop.requireGoneAfterItsTime(t, map[string]string{})
		})
	}
}

// TestADryRunNamesWhatItWouldDelete, on both sides, and changes nothing.
func TestADryRunNamesWhatItWouldDelete(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.remove(t, "plan.txt")
	laptop.index(t)
	if rep := laptop.sync(t, Options{DryRun: true}); !slices.Equal(rep.Deletions.Sent, []string{"plan.txt"}) {
		t.Errorf("deletions = %+v, want plan.txt named", rep.Deletions)
	}
	requireEverywhere(t, map[string]string{"plan.txt": "plan"}, f.hub, desktop)
	laptop.syncs(t)

	if rep := desktop.sync(t, Options{DryRun: true}); !slices.Equal(rep.Fetch.Removed, []string{"plan.txt"}) {
		t.Errorf("fetch = %+v, want plan.txt named", rep.Fetch)
	}

	desktop.requireFiles(t, map[string]string{"plan.txt": "plan"})
	desktop.syncs(t)
	desktop.requireFiles(t, map[string]string{})
}

// TestManyDeletionsWait until a person confirms them. New files still travel.
func TestManyDeletionsWait(t *testing.T) {
	f, laptop, desktop := pair(t)
	for i := range 99 {
		laptop.write(t, fmt.Sprintf("photos/%d.jpg", i), fmt.Sprint("photo ", i))
	}
	laptop.syncs(t)
	desktop.syncs(t)
	for i := range 30 {
		laptop.remove(t, fmt.Sprintf("photos/%d.jpg", i))
	}
	laptop.write(t, "new.txt", "new")

	rep := laptop.syncs(t)

	if len(rep.Deletions.Waiting) != 30 || len(rep.Deletions.Sent) != 0 || !strings.Contains(rep.WhyPartial(), "squirrel sync pics --confirm-deletions") {
		t.Errorf("deletions = %d waiting, %d sent, note %q", len(rep.Deletions.Waiting), len(rep.Deletions.Sent), rep.WhyPartial())
	}
	if run := laptop.lastRun(t, false); !strings.Contains(run.Error.String, "30 file(s)") {
		t.Errorf("the run's note = %q", run.Error.String)
	}
	if n := len(desktop.syncs(t).Fetch.Removed); n != 0 || len(desktop.visible(t)) != 101 {
		t.Errorf("the desktop removed %d and has %d files", n, len(desktop.visible(t)))
	}
	if rep := laptop.sync(t, Options{ConfirmDeletions: true}); len(rep.Deletions.Sent) != 30 {
		t.Errorf("confirmed: %d sent", len(rep.Deletions.Sent))
	}
	if n := len(desktop.syncs(t).Fetch.Removed); n != 30 {
		t.Errorf("the desktop removed %d, want 30", n)
	}
	requireEverywhere(t, laptop.visible(t), f.hub, desktop)
}

// TestAConfirmationOutlivesACut: the hub hears nothing of the confirmed deletions, or
// its answer is lost. The next sync ends them and asks nobody again.
func TestAConfirmationOutlivesACut(t *testing.T) {
	for name, heard := range map[string]bool{"the hub heard": true, "the hub heard nothing": false} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			for i := range 30 {
				laptop.write(t, fmt.Sprintf("photos/%d.jpg", i), fmt.Sprint("photo ", i))
			}
			laptop.syncs(t)
			desktop.syncs(t)
			for i := range 30 {
				laptop.remove(t, fmt.Sprintf("photos/%d.jpg", i))
			}
			laptop.index(t)
			f.refusing("/v1/sync/plan", http.StatusBadGateway, heard)
			refuse := f.intercept
			f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
				return r.URL.Path == "/v1/sync/plan" && refuse(w, r)
			}
			if _, err := SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{ConfirmDeletions: true}); err == nil {
				t.Fatal("the sync went through")
			}
			f.intercept = nil

			if rep := laptop.syncs(t); len(rep.Deletions.Waiting) != 0 {
				t.Errorf("%d deletions wait again", len(rep.Deletions.Waiting))
			}

			desktop.syncs(t)
			requireEverywhere(t, map[string]string{"plan.txt": "plan"}, f.hub, laptop, desktop)
		})
	}
}

// TestDeletionsBelowAnEmptyFolderWait, as when the disk mounted there is away. A
// single file that leaves its folder empty doesn't.
func TestDeletionsBelowAnEmptyFolderWait(t *testing.T) {
	_, laptop, _ := pair(t)
	for i := range 300 {
		laptop.write(t, fmt.Sprintf("photos/%d.jpg", i), fmt.Sprint("photo ", i))
	}
	for i := range 21 {
		laptop.write(t, fmt.Sprintf("disk/films/%d.mov", i), fmt.Sprint("film ", i))
	}
	laptop.write(t, "one/file.txt", "alone")
	laptop.syncs(t)
	if err := os.RemoveAll(laptop.path("disk/films")); err != nil {
		t.Fatal(err)
	}
	laptop.remove(t, "one/file.txt")

	rep := laptop.syncs(t)

	if len(rep.Deletions.Waiting) != 21 || !slices.Equal(rep.Deletions.Sent, []string{"one/file.txt"}) || !strings.Contains(rep.Deletions.Why, `"disk"`) {
		t.Errorf("deletions = %+v, want the films waiting", rep.Deletions)
	}
}

// TestADeletionTheHubCannotCarryOutCostsThatFileAlone: everything else syncs, the
// report names the file, and it goes once the hub can move it.
func TestADeletionTheHubCannotCarryOutCostsThatFileAlone(t *testing.T) {
	f, laptop, _ := pair(t)
	laptop.write(t, "d/a.txt", "a")
	laptop.syncs(t)
	lock := func(mode os.FileMode) {
		if err := os.Chmod(f.hub.path("d"), mode); err != nil {
			t.Fatal(err)
		}
	}
	lock(0o555)
	t.Cleanup(func() { _ = os.Chmod(f.hub.path("d"), 0o755) })
	laptop.remove(t, "d/a.txt")
	laptop.write(t, "new.txt", "new")

	rep := laptop.syncs(t)

	if !slices.Equal(rep.Deletions.Kept, []string{"d/a.txt"}) {
		t.Errorf("deletions = %+v, want d/a.txt kept", rep.Deletions)
	}
	f.hub.requireFiles(t, map[string]string{"plan.txt": "plan", "new.txt": "new", "d/a.txt": "a"})
	deleted, err := agent.Delete(t.Context(), f.hub.store, f.hub.vol, agent.DeleteOptions{Paths: []string{"d/a.txt", "new.txt"}, Operator: "test"})
	if err != nil || len(deleted.Deleted) != 1 || len(deleted.Left) != 1 || deleted.Left[0].Path != "d/a.txt" {
		t.Errorf("delete = %+v, %v, want new.txt deleted and d/a.txt left", deleted, err)
	}
	lock(0o755)
	if rep := laptop.syncs(t); !slices.Equal(rep.Deletions.Sent, []string{"d/a.txt"}) {
		t.Errorf("deletions = %+v, want d/a.txt deleted now", rep.Deletions)
	}
}

// TestARemovalThatFailsIsNamedOnce: the report does not also promise that the
// next sync removes the file.
func TestARemovalThatFailsIsNamedOnce(t *testing.T) {
	_, laptop, desktop := pair(t)
	laptop.write(t, "d/a.txt", "a")
	laptop.syncs(t)
	desktop.syncs(t)
	desktop.remove(t, "d/a.txt")
	desktop.syncs(t)
	if err := os.Chmod(laptop.path("d"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(laptop.path("d"), 0o755) })
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	if rep.Status != store.RunStatusPartial || len(rep.Fetch.Failed) != 1 || len(rep.Deletions.Outdated) != 0 {
		t.Errorf("sync ended %s with failed %+v and outdated %q, want the failure alone", rep.Status, rep.Fetch.Failed, rep.Deletions.Outdated)
	}
}

// TestADryRunWithAnEditAndANewFileSucceeds: it compares nothing that it didn't
// send.
func TestADryRunWithAnEditAndANewFileSucceeds(t *testing.T) {
	_, laptop, _ := pair(t)
	laptop.write(t, "plan.txt", "an edit")
	laptop.write(t, "new.txt", "new")
	laptop.index(t)

	rep := laptop.sync(t, Options{DryRun: true})

	if rep.Status != store.RunStatusSuccess || len(rep.NodeVerify.Mismatched)+len(rep.NodeVerify.Missing) != 0 {
		t.Errorf("dry run = %s, verify %+v, want success", rep.Status, rep.NodeVerify)
	}
}
