package sync

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/sqlitefiles/sqlitefilestest"
	"github.com/mbertschler/squirrel/store"
)

// hubName is the n-th name under which the hub keeps a change of its own file.
func hubName(n int) string {
	name := ownName("plan", "hub")
	if n > 1 {
		name = strings.TrimSuffix(name, ").txt") + ", " + strconv.Itoa(n) + ").txt"
	}
	return name
}

// changedOnHub is an archive whose hub has another plan.txt on its disk than the
// one both laptops have.
func changedOnHub(t *testing.T) (f *fleet, laptop, desktop *machine) {
	t.Helper()
	f, laptop, desktop = archivePair(t)
	f.hub.adds(t, "plan.txt", "on the hub")
	return f, laptop, desktop
}

func requireRestored(t *testing.T, rep Report, keptAs string) {
	t.Helper()
	want := []NodeConflict{{Path: "plan.txt", KeptAs: keptAs}}
	if rep.Status != store.RunStatusSuccess || !slices.Equal(rep.NodeRestored, want) || len(rep.Fetch.Left) != 0 {
		t.Errorf("sync = %s (%s), restored %+v, left %v; want success, %+v and none", rep.Status, rep.WhyPartial(), rep.NodeRestored, rep.Fetch.Left, want)
	}
}

func requireNotRestored(t *testing.T, rep Report) {
	t.Helper()
	if len(rep.NodeRestored) != 0 {
		t.Errorf("restored %+v, want none", rep.NodeRestored)
	}
}

func TestTheOriginalReturnsAfterAChangeOnTheHub(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)

	requireRestored(t, laptop.syncs(t), hubName(1))

	want := map[string]string{"plan.txt": "plan", hubName(1): "on the hub"}
	f.hub.requireFiles(t, want)
	f.settled(t, want, laptop, desktop)
}

func TestAChangeOnTheHubAndOnALaptopEndTheSameInBothOrders(t *testing.T) {
	for name, editedFirst := range map[string]bool{"the edited one first": true, "the original first": false} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := changedOnHub(t)
			desktop.write(t, "plan.txt", "from the desktop")
			if editedFirst {
				rep := desktop.meets(t)
				if !rep.NodeConflicts[0].Archived || len(rep.Fetch.Left) != 0 {
					t.Errorf("conflicts %+v, left %v", rep.NodeConflicts, rep.Fetch.Left)
				}
				desktop.requireFiles(t, map[string]string{"plan.txt": "on the hub", ownName("plan", "desktop"): "from the desktop"})
				requireRestored(t, laptop.syncs(t), hubName(1))
			} else {
				requireRestored(t, laptop.syncs(t), hubName(1))
				desktop.meets(t)
			}

			f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "on the hub", ownName("plan", "desktop"): "from the desktop"}, laptop, desktop)
		})
	}
}

func TestAHubsVersionKeepsTheNameWhereNoMachineHasTheOriginal(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)
	laptop.write(t, "plan.txt", "from the laptop")
	desktop.write(t, "plan.txt", "from the desktop")

	requireNotRestored(t, laptop.meets(t))
	requireNotRestored(t, desktop.meets(t))

	f.settled(t, map[string]string{"plan.txt": "on the hub", ownName("plan", "laptop"): "from the laptop",
		ownName("plan", "desktop"): "from the desktop"}, laptop, desktop)
}

// TestEveryChangeOnTheHubEndsBesideTheOriginal, whichever of the machines which
// took one of them syncs first, and whether the original came from a laptop or
// was first on the hub.
func TestEveryChangeOnTheHubEndsBesideTheOriginal(t *testing.T) {
	orders := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, fromHub := range []bool{false, true} {
		for _, order := range orders {
			t.Run(fmt.Sprint(order, " from the hub: ", fromHub), func(t *testing.T) {
				f, machines := threeChanges(t, fromHub)

				returned := false
				for _, i := range slices.Concat(order, []int{0, 1, 2, 0, 1, 2}) {
					machines[i].index(t)
					machines[i].sync(t, Options{})
					atName := f.hub.visible(t)["plan.txt"]
					if returned && atName != "plan" {
						t.Fatalf("%q took the name from the original", atName)
					}
					returned = returned || atName == "plan"
				}

				for _, m := range machines {
					m.syncs(t)
				}
				got := f.hub.visible(t)
				want := []string{"first change", "plan", "second change", "third change"}
				if bodies := slices.Sorted(maps.Values(got)); got["plan.txt"] != "plan" || !slices.Equal(bodies, want) {
					t.Errorf("the hub holds %q, want plan at the name and each version once", got)
				}
				requireEverywhere(t, got, machines...)
			})
		}
	}
}

// TestAMachineWhichGaveUpTheOriginalEndsBesideIt: it took a change on the hub in
// its place, and syncs before or after the machine which still has the original.
func TestAMachineWhichGaveUpTheOriginalEndsBesideIt(t *testing.T) {
	gaveUp := map[string]func(t *testing.T, m *machine){
		"edited": func(t *testing.T, m *machine) {
			m.write(t, "plan.txt", "from the desktop")
			m.meets(t)
		},
		"dropped": func(t *testing.T, m *machine) {
			m.remove(t, "plan.txt")
			m.syncs(t)
		},
	}
	for how, giveUp := range gaveUp {
		for _, origin := range []struct{ fromHub, originalFirst bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
			fromHub, originalFirst := origin.fromHub, origin.originalFirst
			t.Run(fmt.Sprint(how, " from the hub: ", fromHub, " original first: ", originalFirst), func(t *testing.T) {
				f := newFleet(t)
				f.hub.vol.Mode = archive
				laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
				if fromHub {
					f.hub.adds(t, "plan.txt", "plan")
				} else {
					laptop.write(t, "plan.txt", "plan")
				}
				laptop.syncs(t)
				desktop.syncs(t)
				f.hub.adds(t, "plan.txt", "first change")
				giveUp(t, desktop)
				f.hub.adds(t, "plan.txt", "second change")
				if originalFirst {
					requireRestored(t, laptop.syncs(t), hubName(1))
					desktop.index(t)
					requireNotRestored(t, desktop.sync(t, Options{}))
				} else {
					desktop.syncs(t)
					requireRestored(t, laptop.syncs(t), hubName(2))
				}

				got := f.hub.visible(t)
				bodies := slices.Sorted(maps.Values(got))
				want := []string{"first change", "plan", "second change"}
				if how == "edited" {
					want = []string{"first change", "from the desktop", "plan", "second change"}
				}
				if got["plan.txt"] != "plan" || !slices.Equal(bodies, want) {
					t.Errorf("the hub holds %q, want plan at the name and each version once", got)
				}
			})
		}
	}
}

// threeChanges is an archive whose hub changed plan.txt three times. The first
// machine has the original, and the others took one change each.
func threeChanges(t *testing.T, fromHub bool) (*fleet, []*machine) {
	t.Helper()
	f := newFleet(t)
	f.hub.vol.Mode = archive
	laptop, phone, tablet := newMachine(t, f, "laptop"), newMachine(t, f, "phone"), newMachine(t, f, "tablet")
	if fromHub {
		f.hub.adds(t, "plan.txt", "plan")
	} else {
		laptop.write(t, "plan.txt", "plan")
	}
	laptop.syncs(t)
	f.hub.adds(t, "plan.txt", "first change")
	phone.syncs(t)
	f.hub.adds(t, "plan.txt", "second change")
	tablet.syncs(t)
	f.hub.adds(t, "plan.txt", "third change")
	return f, []*machine{laptop, phone, tablet}
}

func TestAMachineWithAChangeInBetweenKeepsItBesideTheOriginal(t *testing.T) {
	_, machines := threeChanges(t, false)
	laptop, phone := machines[0], machines[1]
	requireRestored(t, laptop.syncs(t), hubName(1))

	if rep := phone.meets(t); len(rep.Fetch.Left) != 0 {
		t.Errorf("left %v, want none", rep.Fetch.Left)
	}

	phone.requireFiles(t, map[string]string{"plan.txt": "plan", hubName(1): "third change", ownName("plan", "phone"): "first change"})
}

func TestAFileWhichAMachinePutAtTheNameStaysOverAnOlderOriginal(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)
	if _, err := agent.Delete(context.Background(), f.hub.store, f.hub.vol, agent.DeleteOptions{Paths: []string{"plan.txt"}, Operator: "test"}); err != nil {
		t.Fatal(err)
	}
	phone := newMachine(t, f, "phone")
	phone.write(t, "plan.txt", "a new plan")
	phone.syncs(t)

	requireNotRestored(t, laptop.meets(t))

	f.settled(t, map[string]string{"plan.txt": "a new plan", ownName("plan", "laptop"): "plan"}, laptop, desktop, phone)
}

// TestAReplacementStaysInPlace, over a laptop which still has the original: also
// where the hub lost its copy of that one.
func TestAReplacementStaysInPlace(t *testing.T) {
	for name, lost := range map[string]bool{"the hub has the original": false, "the hub lost the original": true} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := archivePair(t)
			edited := laptop.editedBeside(t)
			laptop.replaces(t, edited, f)
			laptop.syncs(t)
			if lost {
				if err := os.Remove(f.hub.path(f.replacedOnHub(t))); err != nil {
					t.Fatal(err)
				}
				f.hub.index(t)
			}
			desktop.index(t)

			requireNotRestored(t, desktop.sync(t, Options{}))

			want := map[string]string{"plan.txt": "another plan"}
			if lost {
				want[ownName("plan", "desktop")] = "plan"
			}
			f.settled(t, want, laptop, desktop)
		})
	}
}

// TestAReplacementByTheHubsChangeStaysInPlace once the original returned, though
// the hub lost its copy of that one.
func TestAReplacementByTheHubsChangeStaysInPlace(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)
	laptop.syncs(t)
	laptop.syncs(t)
	laptop.replaces(t, hubName(1), f)
	laptop.syncs(t)
	if err := os.Remove(f.hub.path(f.replacedOnHub(t))); err != nil {
		t.Fatal(err)
	}
	f.hub.index(t)
	desktop.index(t)

	requireNotRestored(t, desktop.sync(t, Options{}))

	f.settled(t, map[string]string{"plan.txt": "on the hub", ownName("plan", "desktop"): "plan"}, laptop, desktop)
}

// TestWhatTheHubsDiskHasWhenTheOriginalReturns: the file is read again right
// before it makes way.
func TestWhatTheHubsDiskHasWhenTheOriginalReturns(t *testing.T) {
	cases := map[string]struct {
		happens func(t *testing.T, hub *machine)
		want    map[string]string
		history string
	}{
		"damage": {func(t *testing.T, hub *machine) { hub.damage(t, "plan.txt") },
			map[string]string{"plan.txt": "plan"}, "##########"},
		"a change since the index run": {func(t *testing.T, hub *machine) { hub.write(t, "plan.txt", "changed once more") },
			map[string]string{"plan.txt": "plan", hubName(1): "changed once more"}, ""},
		"the original itself": {func(t *testing.T, hub *machine) { hub.write(t, "plan.txt", "plan") },
			map[string]string{"plan.txt": "plan"}, ""},
		"a copy beside it already": {func(t *testing.T, hub *machine) { hub.adds(t, hubName(1), "on the hub") },
			map[string]string{"plan.txt": "plan", hubName(1): "on the hub"}, "on the hub"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := changedOnHub(t)
			c.happens(t, f.hub)
			laptop.index(t)

			if rep := laptop.sync(t, Options{}); rep.Status != store.RunStatusSuccess {
				t.Errorf("sync = %s (%s)", rep.Status, rep.WhyPartial())
			}

			if got := f.hub.visible(t); !maps.Equal(got, c.want) {
				t.Errorf("the hub holds %q, want %q", got, c.want)
			}
			if c.history != "" {
				f.hub.requireInHistory(t, "plan.txt", c.history)
			}
			f.settled(t, c.want, laptop, desktop)
		})
	}
}

func TestAFileSavedOnTheHubDuringTheUploadMakesWayToo(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)
	f.during("/v1/sync/content/", func() { f.hub.write(t, "plan.txt", "saved just now") })

	requireRestored(t, laptop.syncs(t), hubName(1))

	f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "saved just now"}, laptop, desktop)
}

// TestAChangeWhichASyncFoundOnTheHubIsUndoneToo: a file saved there after the
// original arrived, which the check of that sync lists.
func TestAChangeWhichASyncFoundOnTheHubIsUndoneToo(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)
	f.during("/v1/sync/verify", func() { f.hub.write(t, "plan.txt", "saved after it") })
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	requireNotRestored(t, rep)
	f.hub.requireFiles(t, map[string]string{"plan.txt": "saved after it", hubName(1): "on the hub"})
	if deleted, err := f.hub.store.GetDeleted(context.Background(), f.hub.volumeID(t), "plan.txt"); err != nil || deleted != nil {
		t.Errorf("a file which is there counts as deleted: %x (%v)", deleted, err)
	}
	desktop.index(t)
	requireRestored(t, desktop.sync(t, Options{}), hubName(2))
	f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "on the hub", hubName(2): "saved after it"}, laptop, desktop)
}

func TestANameTakenByTheSameSyncIsNotGivenToTheHubsChange(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)
	laptop.write(t, hubName(1), "a file of the laptop")

	requireRestored(t, laptop.syncs(t), hubName(2))

	f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "a file of the laptop", hubName(2): "on the hub"}, laptop, desktop)
}

// TestAnOriginalReturnsThoughTheHubHasItsContentElsewhere: a rename, a
// replacement or an equal file leaves the content under another name there.
func TestAnOriginalReturnsThoughTheHubHasItsContentElsewhere(t *testing.T) {
	cases := map[string]struct {
		// arrange leaves name with body on the hub and on laptop.
		arrange    func(t *testing.T, f *fleet, laptop *machine)
		name, body string
	}{
		"renamed to the name": {func(t *testing.T, _ *fleet, laptop *machine) {
			laptop.write(t, "IMG_1.txt", "a cat")
			laptop.syncs(t)
			if err := os.Rename(laptop.path("IMG_1.txt"), laptop.path("cat.txt")); err != nil {
				t.Fatal(err)
			}
		}, "cat.txt", "a cat"},
		"replaced": {func(t *testing.T, f *fleet, laptop *machine) {
			laptop.replaces(t, laptop.editedBeside(t), f)
		}, "plan.txt", "another plan"},
		"replaced, then put back": {func(t *testing.T, f *fleet, laptop *machine) {
			laptop.replaces(t, laptop.editedBeside(t), f)
			laptop.syncs(t)
			laptop.write(t, ownName("plan", "laptop"), "plan")
			laptop.syncs(t)
			laptop.replaces(t, ownName("plan", "laptop"), f)
		}, "plan.txt", "plan"},
		"one of two equal files": {func(t *testing.T, _ *fleet, laptop *machine) {
			laptop.write(t, "cat.txt", "a cat")
			laptop.write(t, "copy.txt", "a cat")
		}, "cat.txt", "a cat"},
	}
	for how, c := range cases {
		t.Run(how, func(t *testing.T) {
			f, laptop, desktop := archivePair(t)
			c.arrange(t, f, laptop)
			laptop.syncs(t)
			desktop.syncs(t)
			want := f.hub.visible(t)
			f.hub.adds(t, c.name, "on the hub")

			rep := laptop.syncs(t)

			kept := strings.Replace(hubName(1), "plan", strings.TrimSuffix(c.name, ".txt"), 1)
			if restored := []NodeConflict{{Path: c.name, KeptAs: kept}}; !slices.Equal(rep.NodeRestored, restored) {
				t.Errorf("restored %+v, want %+v", rep.NodeRestored, restored)
			}
			want[c.name], want[kept] = c.body, "on the hub"
			f.settled(t, want, laptop, desktop)
		})
	}
}

func TestAnOriginalReturnsOverAFileWrittenInItsPlace(t *testing.T) {
	cases := map[string]struct {
		write func(t *testing.T, f *fleet, desktop *machine)
		over  string
	}{
		"after it was deleted by hand": {func(t *testing.T, f *fleet, _ *machine) {
			f.hub.remove(t, "plan.txt")
			f.hub.index(t)
			f.hub.adds(t, "plan.txt", "another file")
		}, "another file"},
		"a copy of a file from a laptop": {func(t *testing.T, f *fleet, desktop *machine) {
			desktop.write(t, "other.txt", "other")
			desktop.syncs(t)
			f.hub.adds(t, "plan.txt", "other")
		}, "other"},
		"found by a replacement before an index run": {func(t *testing.T, f *fleet, desktop *machine) {
			edited := desktop.editedBeside(t)
			f.hub.write(t, "plan.txt", "on the hub")
			desktop.replaces(t, edited, f)
			desktop.meets(t)
		}, "on the hub"},
	}
	for how, c := range cases {
		t.Run(how, func(t *testing.T) {
			f, laptop, desktop := archivePair(t)
			c.write(t, f, desktop)

			requireRestored(t, laptop.syncs(t), hubName(1))

			if got := f.hub.visible(t); got["plan.txt"] != "plan" || got[hubName(1)] != c.over {
				t.Errorf("the hub holds %q, want plan at the name and %q beside it", got, c.over)
			}
		})
	}
}

// TestAMachineWithTheChangeTakesTheOriginalWhichReturned: the change moved away
// from the name, and nothing was written over it.
func TestAMachineWithTheChangeTakesTheOriginalWhichReturned(t *testing.T) {
	cases := map[string]func(t *testing.T, f *fleet, laptop *machine){
		"which moved beside the name": func(t *testing.T, _ *fleet, laptop *machine) {
			requireRestored(t, laptop.syncs(t), hubName(1))
		},
		"which moved to the history": func(t *testing.T, f *fleet, laptop *machine) {
			f.hub.adds(t, hubName(1), "on the hub")
			requireRestored(t, laptop.syncs(t), hubName(1))
			f.hub.requireInHistory(t, "plan.txt", "on the hub")
		},
		"which the killed hub listed only later": func(t *testing.T, f *fleet, laptop *machine) {
			f.killedAt(t, 3)
			f.hub.index(t)
			laptop.syncs(t)
		},
	}
	for how, returns := range cases {
		t.Run(how, func(t *testing.T) {
			f, laptop, desktop := changedOnHub(t)
			phone := newMachine(t, f, "phone")
			phone.syncs(t)
			returns(t, f, laptop)

			phone.syncs(t)

			if got := phone.visible(t)["plan.txt"]; got != "plan" {
				t.Errorf("the phone has %q at the name, want the original", got)
			}
			f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "on the hub"}, laptop, desktop, phone)
		})
	}
}

func TestAReplacementStaysAfterTheHubsIndexWentBack(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	edited := laptop.editedBeside(t)
	goesBack := f.hub.backUp(t)
	laptop.replaces(t, edited, f)
	laptop.syncs(t)
	goesBack()
	f.serve(t)
	f.hub.index(t)
	desktop.index(t)

	requireNotRestored(t, desktop.sync(t, Options{}))

	if got := f.hub.visible(t); got["plan.txt"] != "another plan" {
		t.Errorf("the hub holds %q, want the replacement at the name", got)
	}
}

// TestAReplacementWhichAHubFetchedStaysThere: the sync of that hub moved the
// original to its history, and the index run after it listed it.
func TestAReplacementWhichAHubFetchedStaysThere(t *testing.T) {
	f, further, laptop, onward := chained(t, archive, archive)
	onward.syncs(t)
	other := newMachine(t, further, "other")
	other.syncs(t)
	other.replaces(t, other.editedBeside(t), further)
	other.syncs(t)
	onward.syncs(t)
	f.hub.requireFiles(t, f.hub.files(t))
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	requireNotRestored(t, rep)
	if got := f.hub.visible(t); got["plan.txt"] != "another plan" {
		t.Errorf("the hub holds %q, want the replacement at the name", got)
	}
}

// TestADatabaseOpenedOnTheHubDuringTheUploadStays at its name until it is closed.
func TestADatabaseOpenedOnTheHubDuringTheUploadStays(t *testing.T) {
	f, laptop, _ := archivePair(t)
	sqlitefilestest.Make(t, laptop.path("cat.db"), "wal", "first")
	laptop.syncs(t)
	edit := sqlitefilestest.Open(t, f.hub.path("cat.db"))
	edit.Run("insert into r values('on the hub')", "pragma wal_checkpoint(truncate)")
	edit.Close()
	f.hub.index(t)
	var program *sqlitefilestest.Program
	f.during("/v1/sync/content/", func() {
		program = sqlitefilestest.Open(t, f.hub.path("cat.db"))
		program.Run("select count(*) from r")
	})
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	requireNotRestored(t, rep)
	if rep.Status != store.RunStatusPartial {
		t.Errorf("sync = %s, want partial", rep.Status)
	}
	requireRows(t, f.hub.path("cat.db"), "first", "on the hub")
	program.Close()
	if restored := laptop.syncs(t).NodeRestored; len(restored) != 1 {
		t.Errorf("restored %+v once the program closed it, want cat.db", restored)
	}
	requireRows(t, f.hub.path("cat.db"), "first")
}

// TestTheReportNamesTheOriginalsWhichAreGone: this machine gave its own away, and
// the hub changed its copy.
func TestTheReportNamesTheOriginalsWhichAreGone(t *testing.T) {
	gone := map[string]func(t *testing.T, m *machine){
		"offloaded": func(t *testing.T, m *machine) {
			if got := m.offloads(t, false, "plan.txt")["plan.txt"]; got != "offloaded" {
				t.Fatalf("offload = %s", got)
			}
		},
		"removed": func(t *testing.T, m *machine) { m.remove(t, "plan.txt") },
	}
	for how, giveAway := range gone {
		t.Run(how, func(t *testing.T) {
			f, laptop, desktop := archivePair(t)
			giveAway(t, laptop)
			f.hub.adds(t, "plan.txt", "on the hub")

			rep := laptop.syncs(t)

			want := []string{"plan.txt was changed on hub itself, and the version that was offloaded or removed here " +
				"is no longer at that name there. A machine that still has it sends it back with its next sync."}
			if !slices.Equal(rep.Warnings, want) {
				t.Errorf("warnings = %q, want %q", rep.Warnings, want)
			}
			if how == "removed" {
				want = nil
			}
			if rep := laptop.syncs(t); !slices.Equal(rep.Warnings, want) {
				t.Errorf("warnings = %q with the next sync, want %q", rep.Warnings, want)
			}
			desktop.syncs(t)
			if rep := laptop.syncs(t); len(rep.Warnings) != 0 {
				t.Errorf("warnings = %q once the original returned", rep.Warnings)
			}
		})
	}
}

func TestTheWarningEndsOnceTheHubsChangeIsRenamedThere(t *testing.T) {
	f, laptop, _ := archivePair(t)
	laptop.offloads(t, false, "plan.txt")
	f.hub.adds(t, "plan.txt", "on the hub")
	laptop.syncs(t)
	if err := os.Rename(f.hub.path("plan.txt"), f.hub.path("other.txt")); err != nil {
		t.Fatal(err)
	}
	f.hub.index(t)

	if rep := laptop.syncs(t); len(rep.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", rep.Warnings)
	}
}

func TestTheReportCountsSeveralOriginalsWhichAreGone(t *testing.T) {
	f, laptop, _ := archivePair(t)
	laptop.write(t, "cat.txt", "a cat")
	laptop.syncs(t)
	for _, rel := range []string{"cat.txt", "plan.txt"} {
		laptop.offloads(t, false, rel)
		f.hub.adds(t, rel, "on the hub: "+rel)
	}

	rep := laptop.syncs(t)

	want := []string{`2 files were changed on hub itself, and the versions that were offloaded or removed here are no longer at those names there, ` +
		`such as "cat.txt", "plan.txt". A machine that still has them sends them back with its next sync.`}
	if !slices.Equal(rep.Warnings, want) {
		t.Errorf("warnings = %q, want %q", rep.Warnings, want)
	}
}

// TestAnOffloadedFileWhichWasReplacedGetsNoWarning, and a sync asks nothing about
// an offloaded file for which the hub lists the content it had.
func TestAnOffloadedFileWhichWasReplacedGetsNoWarning(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	desktop.offloads(t, false, "plan.txt")
	asked := 0
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/sync/held" {
			asked++
		}
		return false
	}
	desktop.syncs(t)
	if asked != 0 {
		t.Errorf("asked %d times with nothing to ask about", asked)
	}
	f.intercept = nil
	laptop.replaces(t, laptop.editedBeside(t), f)
	laptop.syncs(t)

	if rep := desktop.syncs(t); len(rep.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", rep.Warnings)
	}
}

func TestAFailedUploadLeavesTheHubsChangeAtItsName(t *testing.T) {
	f, laptop, desktop := changedOnHub(t)
	f.refusing("/v1/sync/content/", http.StatusConflict, false)
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	requireNotRestored(t, rep)
	if rep.Status != store.RunStatusPartial {
		t.Errorf("sync = %s, want partial", rep.Status)
	}
	f.hub.requireFiles(t, map[string]string{"plan.txt": "on the hub"})
	f.intercept = nil
	requireRestored(t, laptop.syncs(t), hubName(1))
	f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "on the hub"}, laptop, desktop)
}

func TestADryRunNamesTheOriginalWhichWouldReturn(t *testing.T) {
	f, laptop, _ := changedOnHub(t)
	laptop.index(t)

	rep := laptop.sync(t, Options{DryRun: true})

	if want := []NodeConflict{{Path: "plan.txt", KeptAs: hubName(1)}}; !slices.Equal(rep.NodeRestored, want) ||
		len(rep.Fetch.Replaced)+len(rep.Fetch.Left)+len(rep.NodeBehind) != 0 {
		t.Errorf("restored %+v, fetch %+v, behind %q", rep.NodeRestored, rep.Fetch, rep.NodeBehind)
	}
	f.hub.requireFiles(t, map[string]string{"plan.txt": "on the hub"})
}

func TestADatabaseInUseOnTheHubStaysAtItsName(t *testing.T) {
	f, laptop, _ := archivePair(t)
	sqlitefilestest.Make(t, laptop.path("cat.db"), "wal", "first")
	laptop.syncs(t)
	sqlitefilestest.Open(t, f.hub.path("cat.db")).Run("insert into r values('on the hub')", "pragma wal_checkpoint(truncate)")
	f.hub.index(t)
	program := sqlitefilestest.Open(t, f.hub.path("cat.db"))
	program.Run("select count(*) from r")
	laptop.index(t)

	rep := laptop.sync(t, Options{})

	if !slices.Equal(rep.NodeBehind, []string{"cat.db"}) || len(rep.NodeRestored) != 0 {
		t.Errorf("behind %q, restored %+v; want cat.db behind", rep.NodeBehind, rep.NodeRestored)
	}
	stays := []FailedFile{{Object: "cat.db", Message: "the file here stays: hub doesn't have this version: other content was written over it there"}}
	if !slices.Equal(rep.Fetch.Left, stays) {
		t.Errorf("left %v, want %v", rep.Fetch.Left, stays)
	}
	requireRows(t, f.hub.path("cat.db"), "first", "on the hub")
	program.Close()
}

// TestTheOriginalReturnsAfterTheHubsIndexWentBack to before the change.
func TestTheOriginalReturnsAfterTheHubsIndexWentBack(t *testing.T) {
	f, laptop, desktop := archivePair(t)
	goesBack := f.hub.backUp(t)
	f.hub.adds(t, "plan.txt", "on the hub")
	goesBack()
	f.serve(t)
	f.hub.index(t)

	laptop.syncs(t)

	f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "on the hub"}, laptop, desktop)
}

// killedAt leaves the hub as when its program was killed after that many steps of
// making way for the original, and starts it again.
func (f *fleet) killedAt(t *testing.T, steps int) {
	t.Helper()
	ctx, s := context.Background(), f.hub.store
	volume := f.hub.volumeID(t)
	row, err := s.GetByPath(ctx, volume, "plan.txt")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := s.GetNodeByName(ctx, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.BeginPeerSyncRun(ctx, volume, peer.ID, time.Now().UnixNano(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	moved := row
	moved.Path, moved.FirstSeenRunID, moved.LastSeenRunID = hubName(1), run, run
	do := []func() error{
		func() error {
			return s.MarkDeleted(ctx, volume, run, store.AgreedFile{Path: row.Path, Blake3: row.Blake3})
		},
		func() error { return s.SupersedeLivePath(ctx, volume, run, row.Path) },
		func() error { return os.Rename(f.hub.path(row.Path), f.hub.path(moved.Path)) },
		func() error { return s.RecordArrival(ctx, moved, nil) },
	}
	for _, step := range do[:steps] {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinishRun(ctx, run, store.RunStatusFailed, "killed", 0); err != nil {
		t.Fatal(err)
	}
	f.serve(t)
}

// TestAHubKilledWhileMakingWayEndsAsOneWhichWasNot, also where it syncs on to a
// further hub, which got the change as a new file, and where an index run or
// another machine comes first. A file which no index run has listed yet at its
// new name is not known there, so a machine which puts the change back before one
// does gets a second copy.
func TestAHubKilledWhileMakingWayEndsAsOneWhichWasNot(t *testing.T) {
	steps := []string{"before the deletion is recorded", "before the row is taken out", "before the rename",
		"before the file is listed at its new name", "before the original arrives"}
	for n, name := range steps {
		for _, first := range []string{"the laptop", "an index run of the hub", "a machine with the change"} {
			t.Run(name+", then "+first, func(t *testing.T) {
				f, further, laptop, onward := chained(t, archive, archive)
				f.hub.adds(t, "plan.txt", "on the hub")
				onward.syncs(t)
				phone := newMachine(t, f, "phone")
				phone.syncs(t)
				f.killedAt(t, n)
				switch first {
				case "an index run of the hub":
					f.hub.index(t)
				case "a machine with the change":
					phone.index(t)
					phone.sync(t, Options{})
				}

				laptop.index(t)
				laptop.sync(t, Options{})
				f.hub.index(t)
				onward.index(t)
				onward.sync(t, Options{})

				want := map[string]string{"plan.txt": "plan", hubName(1): "on the hub"}
				if n == 3 && first == "a machine with the change" {
					want[hubName(2)] = "on the hub"
				}
				f.settled(t, want, laptop, phone)
				onward.syncs(t)
				requireEverywhere(t, want, f.hub, further.hub)
			})
		}
	}
}

// TestAChangeOnTheHubReachesAFurtherHubAndIsUndoneThere, which got it as a new
// file.
func TestAChangeOnTheHubReachesAFurtherHubAndIsUndoneThere(t *testing.T) {
	f, further, laptop, onward := chained(t, archive, archive)
	f.hub.adds(t, "plan.txt", "on the hub")
	onward.syncs(t)
	further.hub.requireFiles(t, map[string]string{"plan.txt": "on the hub"})

	laptop.syncs(t)
	onward.syncs(t)

	want := map[string]string{"plan.txt": "plan", hubName(1): "on the hub"}
	requireEverywhere(t, want, f.hub, further.hub)
	further.hub.requireInHistory(t, "plan.txt", "on the hub")
}

// TestAnOriginalPutBackByHandBesideTheHubsChangeLeavesItWrittenOver: the hub
// keeps that copy under the name of the machine which made it.
func TestAnOriginalPutBackByHandBesideTheHubsChangeLeavesItWrittenOver(t *testing.T) {
	f, laptop, _ := changedOnHub(t)
	phone := newMachine(t, f, "phone")
	phone.syncs(t)
	phone.write(t, "plan.txt", "plan")
	phone.meets(t)

	requireRestored(t, laptop.syncs(t), hubName(1))

	f.settled(t, map[string]string{"plan.txt": "plan", hubName(1): "on the hub", ownName("plan", "phone"): "plan"}, laptop, phone)
}
