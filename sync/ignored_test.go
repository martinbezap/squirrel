package sync

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

const view = ".DS_Store"

// requireListed requires that the index has a present row at rel, or none.
func (m *machine) requireListed(t *testing.T, rel string, want bool) {
	t.Helper()
	row, err := m.store.GetByPath(t.Context(), m.volumeID(t), rel)
	if err != nil && !store.IsNotFound(err) {
		t.Fatal(err)
	}
	if got := err == nil && row.Status == store.StatusPresent; got != want {
		t.Errorf("%s lists %s: %v (%s), want %v", m.store.Path(), rel, got, row.Status, want)
	}
}

// rewrite gives every machine a view of its own and lets the laptops sync twice.
func (f *fleet) rewrite(t *testing.T, laptops ...*machine) {
	t.Helper()
	for round := range 2 {
		for _, m := range laptops {
			m.syncs(t)
			m.write(t, view, fmt.Sprintf("view %d of %s", round, m.store.Path()))
			m.write(t, "trips/"+view, "a view of "+m.store.Path())
			m.write(t, "plan.txt", fmt.Sprintf("plan %d of %s", round, m.store.Path()))
			m.syncs(t)
		}
	}
	for _, m := range laptops {
		m.syncs(t)
	}
}

// TestIgnoredNamesStayOnTheirMachine: two laptops write a .DS_Store of their own,
// again and again. No sync carries it, whether or not the hub ignores the name,
// each sync ends as success, and the files beside it still travel.
func TestIgnoredNamesStayOnTheirMachine(t *testing.T) {
	for name, hubIgnores := range map[string]bool{"a hub that ignores the name": true, "a hub that doesn't": false} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			if !hubIgnores {
				f.hub.vol.Ignored = nil
			}
			f.hub.adds(t, view, "the hub's view")
			f.rewrite(t, laptop, desktop)

			laptop.requireContent(t, "plan.txt", "plan 1 of "+desktop.store.Path())
			laptop.requireContent(t, view, "view 1 of "+laptop.store.Path())
			desktop.requireContent(t, view, "view 1 of "+desktop.store.Path())
			f.hub.requireContent(t, view, "the hub's view")
			for _, m := range []*machine{laptop, desktop} {
				m.requireListed(t, view, false)
				m.requireListed(t, "trips/"+view, false)
				if got := m.visible(t); len(got) != 3 {
					t.Errorf("%s has %q, want no second file", m.store.Path(), got)
				}
			}
			f.hub.requireListed(t, view, !hubIgnores)
		})
	}
}

// TestAnIndexFromBeforeLetsIgnoredNamesGo: every machine listed and synced the
// view. Ignoring the name takes it out of each index, leaves it on each disk, and
// deletes nothing anywhere.
func TestAnIndexFromBeforeLetsIgnoredNamesGo(t *testing.T) {
	f, laptop, desktop := pair(t)
	machines := []*machine{f.hub, laptop, desktop}
	for _, m := range machines {
		m.vol.Ignored = nil
		m.write(t, "trips/"+view, "a view")
	}
	for _, m := range []*machine{f.hub, laptop, desktop} {
		m.adds(t, "trips/a", "a trip")
	}
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.syncs(t)
	for _, m := range machines {
		m.requireListed(t, "trips/"+view, true)
		m.vol.Ignored = pathselect.Names{view}
	}

	f.hub.index(t)
	for _, m := range []*machine{laptop, desktop, laptop} {
		rep := m.syncs(t)
		if len(rep.Deletions.Sent)+len(rep.Fetch.Removed)+len(rep.NodePendingWarnings) != 0 {
			t.Errorf("sync of %s: deleted %q, removed %q, warnings %q",
				m.store.Path(), rep.Deletions.Sent, rep.Fetch.Removed, rep.NodePendingWarnings)
		}
	}

	for _, m := range machines {
		m.requireListed(t, "trips/"+view, false)
		m.requireListed(t, "trips/a", true)
		m.requireContent(t, "trips/"+view, "a view")
		gone, err := m.store.ListMissing(t.Context())
		if err != nil || len(gone) != 0 {
			t.Errorf("%s: missing %+v, %v, want none", m.store.Path(), gone, err)
		}
	}
}

// TestAPushSendsNoIgnoredNameBeforeTheNextScan, and takes the entry out.
func TestAPushSendsNoIgnoredNameBeforeTheNextScan(t *testing.T) {
	f, laptop, _ := pair(t)
	laptop.vol.Ignored = nil
	laptop.adds(t, view, "a view")
	laptop.vol.Ignored = pathselect.Names{view}

	if rep := laptop.sync(t, Options{}); rep.Status != store.RunStatusSuccess || len(rep.NodeIgnored) != 0 {
		t.Errorf("sync = %s, %s", rep.Status, rep.WhyPartial())
	}
	laptop.requireListed(t, view, false)
	f.hub.requireListed(t, view, false)
}

// TestAHubThatIgnoresANameEndsThePushPartial, says so once, and nothing frees
// such a file, also where the last sync counts without asking.
func TestAHubThatIgnoresANameEndsThePushPartial(t *testing.T) {
	f, laptop, _ := pair(t)
	laptop.vol.Ignored = nil
	laptop.write(t, view, "a view")
	laptop.write(t, "trips/"+view, "another view")
	laptop.index(t)

	for range 2 {
		rep := laptop.sync(t, Options{})
		if rep.Status != store.RunStatusPartial || !slices.Equal(rep.NodeIgnored, []string{view, "trips/" + view}) {
			t.Fatalf("sync ended %s, ignored %q", rep.Status, rep.NodeIgnored)
		}
		if why := rep.WhyPartial(); strings.Count(why, view) != 1 || !strings.Contains(why, "ignored_names") {
			t.Errorf("why = %q, want the name once and the setting", why)
		}
	}
	if got := f.hub.visible(t); len(got) != 1 {
		t.Errorf("the hub has %q, want plan.txt alone", got)
	}

	if _, err := offload.Offload(t.Context(), laptop.store, laptop.vol.Path, offload.Options{
		Name: "pics", Paths: []string{"."}, Require: laptop.vol.OffloadRequires, TrustLastSync: func([]offload.Unlooked) {},
		Machines: map[string]offload.AskHeld{"hub": HeldAsker(f.node)},
	}); err != nil {
		t.Fatal(err)
	}
	laptop.requireContent(t, view, "a view")
	laptop.requireContent(t, "trips/"+view, "another view")
}

// TestOffloadPicksNoIgnoredName: an index from before still lists the view, and a
// sync that counts may have left it out.
func TestOffloadPicksNoIgnoredName(t *testing.T) {
	_, laptop, _ := pair(t)
	laptop.vol.Ignored = nil
	laptop.write(t, view, "a view")
	laptop.index(t)
	laptop.sync(t, Options{})

	rep, err := offload.Offload(t.Context(), laptop.store, laptop.vol.Path, offload.Options{
		Name: "pics", Paths: []string{view}, Require: laptop.vol.OffloadRequires, Ignored: pathselect.Names{view},
		TrustLastSync: func([]offload.Unlooked) {}, Machines: map[string]offload.AskHeld{"hub": HeldAsker(laptop.fleet.node)},
	})
	if err != nil || len(rep.Results) != 0 {
		t.Errorf("offload = %+v, %v, want nothing picked", rep.Results, err)
	}
	laptop.requireContent(t, view, "a view")
}

// TestARestoreFromAMachineLeavesIgnoredNamesOut, unless one is named.
func TestARestoreFromAMachineLeavesIgnoredNamesOut(t *testing.T) {
	f, laptop, _ := pair(t)
	f.hub.vol.Ignored = nil
	f.hub.adds(t, "trips/"+view, "the hub's view")
	laptop.remove(t, "plan.txt")

	restore := func(node *config.Node, paths ...string) Report {
		rep, err := RestoreFromNode(t.Context(), laptop.store, laptop.vol, node, RestoreOptions{InPlace: true, Paths: paths})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	restore(f.node)
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan"})

	restore(f.node, "trips/"+view)
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan", "trips/" + view: "the hub's view"})
}
