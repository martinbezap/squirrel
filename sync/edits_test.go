package sync

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// ownName is what the hub calls this machine's version of a file named stem.txt.
func ownName(stem, machine string) string {
	return fmt.Sprintf("%s (edited on %s, %d %s).txt", stem, machine, time.Now().Day(), time.Now().Month())
}

// pair is a hub and two machines that all have plan.txt with the content "plan".
func pair(t *testing.T) (f *fleet, laptop, desktop *machine) {
	t.Helper()
	f = newFleet(t)
	laptop, desktop = newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
	laptop.write(t, "plan.txt", "plan")
	laptop.syncs(t)
	desktop.syncs(t)
	return f, laptop, desktop
}

// meets indexes and syncs an edit which another version was faster than.
func (m *machine) meets(t *testing.T) Report {
	t.Helper()
	m.index(t)
	rep := m.sync(t, Options{})
	if rep.Status != store.RunStatusPartial || len(rep.NodeConflicts) != 1 || !rep.NodeConflicts[0].Renamed {
		t.Fatalf("sync = %s with conflicts %+v, want partial with one renamed", rep.Status, rep.NodeConflicts)
	}
	return rep
}

func requireEverywhere(t *testing.T, want map[string]string, machines ...*machine) {
	t.Helper()
	for _, m := range machines {
		if got := m.visible(t); !maps.Equal(got, want) {
			t.Errorf("%s has %q, want %q", filepath.Base(m.store.Path()), got, want)
		}
	}
}

// TestAnEditReachesEveryMachine: it travels in both directions, also when it keeps
// the time of the file as the files of a package do, and when it brings an
// earlier content back. Only the hub keeps the versions before.
func TestAnEditReachesEveryMachine(t *testing.T) {
	f, laptop, desktop := pair(t)
	fixed := time.Date(1985, 10, 26, 8, 15, 0, 0, time.UTC)
	edits := []struct {
		on, to *machine
		body   string
	}{
		{desktop, laptop, "plan with a cat"},
		{laptop, desktop, "plan with a cat and a dog"},
		{desktop, laptop, "plan with a cat"},
		{laptop, desktop, "plan with a cat and a dog"},
	}
	for _, e := range edits {
		e.on.write(t, "plan.txt", e.body)
		if err := os.Chtimes(e.on.path("plan.txt"), fixed, fixed); err != nil {
			t.Fatal(err)
		}
		e.on.syncs(t)
		if rep := e.to.syncs(t); !slices.Equal(rep.Fetch.Replaced, []string{"plan.txt"}) || rep.Fetch.Unlisted != "" {
			t.Errorf("fetch = %+v, want plan.txt replaced and listed", rep.Fetch)
		}
		requireEverywhere(t, map[string]string{"plan.txt": e.body}, f.hub, laptop, desktop)
		for _, m := range []*machine{laptop, desktop} {
			m.requireFiles(t, map[string]string{"plan.txt": e.body})
			row, err := m.store.GetByPath(t.Context(), m.volumeID(t), "plan.txt")
			if info, statErr := os.Stat(m.path("plan.txt")); err != nil || statErr != nil || row.SizeBytes != info.Size() || !info.ModTime().Equal(fixed) {
				t.Errorf("the file = (%v, %v) and its row %+v, %v", info, statErr, row, err)
			}
		}
	}
	kept := slices.Sorted(maps.Values(f.hub.files(t)))
	for _, body := range []string{"plan", "plan with a cat", "plan with a cat and a dog"} {
		if !slices.Contains(kept, body) {
			t.Errorf("the hub holds %q, want every version", kept)
		}
	}
}

// TestBothVersionsOfAConflictReachEveryMachine: three machines edit one file. The
// first keeps the name, each other one gets its own, and nothing blocks the path
// afterwards.
func TestBothVersionsOfAConflictReachEveryMachine(t *testing.T) {
	f, laptop, desktop := pair(t)
	tablet := newMachine(t, f, "tablet")
	tablet.syncs(t)
	laptop.write(t, "plan.txt", "from the laptop")
	desktop.write(t, "plan.txt", "from the desktop")
	tablet.write(t, "plan.txt", "from the tablet")

	laptop.syncs(t)
	rep := desktop.meets(t)
	tablet.meets(t)

	if want := (NodeConflict{Path: "plan.txt", KeptAs: ownName("plan", "desktop"), Renamed: true}); rep.NodeConflicts[0] != want {
		t.Errorf("conflict = %+v, want %+v", rep.NodeConflicts[0], want)
	}
	if want := "1 file(s) were edited here and on another machine"; !strings.Contains(desktop.lastRun(t, false).Error.String, want) {
		t.Errorf("the run says %q, want %q", desktop.lastRun(t, false).Error.String, want)
	}
	want := map[string]string{"plan.txt": "from the laptop", ownName("plan", "desktop"): "from the desktop", ownName("plan", "tablet"): "from the tablet"}
	for _, m := range []*machine{laptop, desktop, tablet} {
		m.syncs(t)
		m.requireFiles(t, want)
	}
	requireEverywhere(t, want, f.hub)

	desktop.write(t, "plan.txt", "both together")
	desktop.syncs(t)
	want["plan.txt"] = "both together"
	for _, m := range []*machine{laptop, tablet} {
		m.syncs(t)
		m.requireFiles(t, want)
	}
}

func TestTheSameEditOnTwoMachinesIsNoConflict(t *testing.T) {
	f, laptop, desktop := pair(t)
	for _, m := range []*machine{laptop, desktop} {
		m.write(t, "plan.txt", "the same edit")
		m.syncs(t)
	}
	desktop.write(t, "plan.txt", "one more edit")
	desktop.syncs(t)
	laptop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "one more edit"}, f.hub, laptop, desktop)
}

// TestATurnBackBesideAnEditKeepsBoth: a machine that puts an earlier version back
// on purpose, while another one edits the file, keeps it under a name of its own.
func TestATurnBackBesideAnEditKeepsBoth(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "plan.txt", "plan, second version")
	laptop.syncs(t)
	desktop.syncs(t)
	desktop.write(t, "plan.txt", "plan, third version")
	desktop.syncs(t)
	laptop.write(t, "plan.txt", "plan")

	laptop.meets(t)

	laptop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "plan, third version", ownName("plan", "laptop"): "plan"}, f.hub, laptop)
}

// TestAVersionTheHubLacksStaysOnTheLaptop: the hub's file was cut short under its
// old time, which counts as an edit. The hub never moved the good version to its
// history, so the laptop keeps its own and says where.
func TestAVersionTheHubLacksStaysOnTheLaptop(t *testing.T) {
	f, laptop, _ := pair(t)
	info, err := os.Stat(f.hub.path("plan.txt"))
	if err != nil {
		t.Fatal(err)
	}
	f.hub.write(t, "plan.txt", "pl")
	if err := os.Chtimes(f.hub.path("plan.txt"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	f.hub.index(t)

	rep := laptop.syncs(t)

	if len(rep.Fetch.Kept) != 1 || rep.Fetch.Kept[0].Message != "hub doesn't have this version" {
		t.Fatalf("kept = %+v, want the version before", rep.Fetch.Kept)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "pl", rep.Fetch.Kept[0].Object: "plan"})
	if !strings.HasPrefix(rep.Fetch.Kept[0].Object, HistoryDirName+"/run-") {
		t.Errorf("it is kept at %s, want the history", rep.Fetch.Kept[0].Object)
	}
}

// TestDamageOnALaptopReplacesNothing: a full index finds other bytes under the size
// and time of the good version. Both are kept, and the good one has the name.
func TestDamageOnALaptopReplacesNothing(t *testing.T) {
	f, laptop, desktop := pair(t)
	info, err := os.Stat(laptop.path("plan.txt"))
	if err != nil {
		t.Fatal(err)
	}
	laptop.write(t, "plan.txt", "p#an")
	if err := os.Chtimes(laptop.path("plan.txt"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	laptop.meets(t)

	laptop.syncs(t)
	desktop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "plan", ownName("plan", "laptop"): "p#an"}, f.hub, laptop, desktop)
}

// receives makes m a machine which other ones sync to.
func (m *machine) receives(t *testing.T) {
	t.Helper()
	peer, err := m.store.CreateNode(t.Context(), "camera", "peer://camera")
	if err != nil {
		t.Fatal(err)
	}
	run, err := m.store.BeginPeerSyncRun(t.Context(), m.volumeID(t), peer.ID, 1, "camera")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.FinishRun(t.Context(), run, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatal(err)
	}
}

// TestAMachineThatReceivesKeepsEveryVersion, although the hub has them too.
func TestAMachineThatReceivesKeepsEveryVersion(t *testing.T) {
	_, laptop, desktop := pair(t)
	laptop.receives(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)

	rep := laptop.syncs(t)

	history := fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, rep.RunID)
	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit", history: "plan"})
	if len(rep.Fetch.Kept) != 0 {
		t.Errorf("kept = %+v, want no line for what always stays", rep.Fetch.Kept)
	}
}

// TestOnlyDamageAndLossWarnTheSender: the hub's full index finds a changed file for
// each edit too, whoever made it.
func TestOnlyDamageAndLossWarnTheSender(t *testing.T) {
	cases := map[string]struct {
		change func(t *testing.T, f *fleet, desktop *machine)
		want   string
	}{
		"an edit that a sync brought": {func(t *testing.T, _ *fleet, desktop *machine) {
			desktop.write(t, "plan.txt", "an edit")
			desktop.syncs(t)
		}, ""},
		"an edit made on the hub": {func(t *testing.T, f *fleet, _ *machine) {
			f.hub.write(t, "plan.txt", "an edit")
		}, ""},
		"an edit that the hub fetched": {func(t *testing.T, f *fleet, _ *machine) {
			further := newFleetOf(t, "archive")
			archive := *f.hub
			archive.fleet = further
			archive.syncs(t)
			further.hub.adds(t, "plan.txt", "an edit")
			archive.syncs(t)
			f.hub.requireContent(t, "plan.txt", "an edit")
		}, ""},
		"damage": {func(t *testing.T, f *fleet, _ *machine) {
			info, err := os.Stat(f.hub.path("plan.txt"))
			if err != nil {
				t.Fatal(err)
			}
			f.hub.write(t, "plan.txt", "p#an")
			if err := os.Chtimes(f.hub.path("plan.txt"), info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, "1 damaged, 0 missing"},
		"a loss": {func(t *testing.T, f *fleet, _ *machine) { f.hub.remove(t, "plan.txt") }, "0 damaged, 1 missing"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			tc.change(t, f, desktop)
			f.hub.index(t)

			rep := laptop.sync(t, Options{})

			if got := strings.Join(rep.NodePendingWarnings, "\n"); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("warnings = %q, want %q", got, tc.want)
			}
		})
	}
}

func (m *machine) requireContent(t *testing.T, rel, want string) {
	t.Helper()
	if got, err := os.ReadFile(m.path(rel)); err != nil || string(got) != want {
		t.Errorf("%s = (%q, %v), want %q", rel, got, err, want)
	}
}

// TestFolderViewsStayOnTheirMachine: two Macs each write a .DS_Store of their own,
// again and again. No sync carries it, each ends as success, and the files beside
// it still travel.
func TestFolderViewsStayOnTheirMachine(t *testing.T) {
	f, laptop, desktop := pair(t)
	f.hub.adds(t, ".DS_Store", "the hub's view")
	for round := range 3 {
		for _, m := range []*machine{laptop, desktop} {
			m.syncs(t)
			m.write(t, ".DS_Store", fmt.Sprintf("view %d of %s", round, m.store.Path()))
			m.write(t, "plan.txt", fmt.Sprintf("plan %d of %s", round, m.store.Path()))
			m.syncs(t)
		}
	}
	laptop.syncs(t)

	laptop.requireContent(t, "plan.txt", "plan 2 of "+desktop.store.Path())
	laptop.requireContent(t, ".DS_Store", "view 2 of "+laptop.store.Path())
	desktop.requireContent(t, ".DS_Store", "view 2 of "+desktop.store.Path())
	f.hub.requireContent(t, ".DS_Store", "the hub's view")
	for _, m := range []*machine{laptop, desktop, f.hub} {
		if got := m.visible(t); len(got) != 2 {
			t.Errorf("%s has %q, want no second file", m.store.Path(), got)
		}
	}
	if got := laptop.offloads(t, false, ".DS_Store")[".DS_Store"]; !strings.HasPrefix(got, "kept") {
		t.Errorf("offload of a file no sync carries = %q", got)
	}
}

// TestNothingFreesAFolderView on a machine's word, also where the last sync counts
// without asking. It is no sign of missing durability either.
func TestNothingFreesAFolderView(t *testing.T) {
	_, laptop, _ := pair(t)
	laptop.write(t, ".DS_Store", "a view")
	laptop.syncs(t)

	ready, err := offload.Readiness(t.Context(), laptop.store, offload.ReadinessOptions{
		VolumeID: laptop.volumeID(t), Require: laptop.vol.OffloadRequires, Nodes: map[string]*config.Node{"hub": laptop.fleet.node},
	})
	if err != nil || ready.PresentFiles != 2 || ready.OffloadableFiles != 1 || ready.RefusedFiles["hub"] != 0 {
		t.Errorf("readiness = %+v, %v, want one of two files offloadable and none refused", ready, err)
	}

	if _, err := offload.Offload(t.Context(), laptop.store, laptop.vol.Path, offload.Options{
		Name: "pics", Paths: []string{"."}, Require: laptop.vol.OffloadRequires, TrustLastSync: func([]offload.Unlooked) {},
		Machines: map[string]offload.AskHeld{"hub": HeldAsker(laptop.fleet.node)},
	}); err != nil {
		t.Fatal(err)
	}
	laptop.requireFiles(t, map[string]string{".DS_Store": "a view"})
}

// TestARestoreFromAMachineLeavesFolderViewsOut, unless one is named.
func TestARestoreFromAMachineLeavesFolderViewsOut(t *testing.T) {
	f, laptop, _ := pair(t)
	laptop.write(t, ".DS_Store", "a view")
	laptop.syncs(t)
	f.hub.adds(t, "trips/.DS_Store", "the hub's view")
	laptop.remove(t, ".DS_Store")
	laptop.remove(t, "plan.txt")

	rep, err := RestoreFromNode(t.Context(), laptop.store, laptop.vol, f.node, RestoreOptions{InPlace: true})
	if err != nil || rep.Status != store.RunStatusSuccess || len(rep.Warnings) != 0 {
		t.Errorf("restore = %s, %v, failed %+v, warnings %q", rep.Status, err, rep.Transfer.FailedFiles, rep.Warnings)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan"})

	rep, _ = RestoreFromNode(t.Context(), laptop.store, laptop.vol, f.node, RestoreOptions{InPlace: true, Paths: []string{".DS_Store"}})
	if len(rep.Transfer.FailedFiles) != 1 {
		t.Errorf("restore of the view by name = %+v, want it to fail for lack of a copy", rep)
	}
}

// TestOffloadWaitsForThePushOfAReplacedFile: the version before was sent and
// proven, and none of that frees the one which a sync brought in its place.
func TestOffloadWaitsForThePushOfAReplacedFile(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	var beforeScan string
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/sync/begin" {
			beforeScan = laptop.offloads(t, false, "plan.txt")["plan.txt"]
		}
		return false
	}

	laptop.syncs(t)

	f.intercept = nil
	if beforeScan == "offloaded" {
		t.Error("offload freed the file before an index run listed it")
	}
	if got := laptop.offloads(t, false, "plan.txt")["plan.txt"]; !strings.HasPrefix(got, "kept") {
		t.Errorf("offload after the scan = %q", got)
	}
	laptop.requireContent(t, "plan.txt", "an edit")
	laptop.syncs(t)
	if got := laptop.offloads(t, false, "plan.txt")["plan.txt"]; got != "offloaded" {
		t.Errorf("offload after the next push = %q", got)
	}
}

// TestADryRunNamesWhatItWouldReplace, and changes neither machine.
func TestADryRunNamesWhatItWouldReplace(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.write(t, "list.txt", "a list")
	desktop.syncs(t)
	laptop.adds(t, "list.txt", "another list")
	onHub, here, rows := f.hub.files(t), laptop.files(t), laptop.rows(t)["agreed_files"]

	rep := laptop.sync(t, Options{DryRun: true})

	if !slices.Equal(rep.Fetch.Replaced, []string{"plan.txt"}) || len(rep.NodeConflicts) != 1 || rep.NodeConflicts[0].KeptAs != ownName("list", "laptop") {
		t.Errorf("fetch = %+v, conflicts = %+v, want plan.txt replaced and list.txt kept twice", rep.Fetch, rep.NodeConflicts)
	}
	f.hub.requireFiles(t, onHub)
	laptop.requireFiles(t, here)
	if got := laptop.rows(t)["agreed_files"]; !slices.Equal(got, rows) {
		t.Errorf("agreed = %q, was %q", got, rows)
	}
}

// refusing answers the machine's calls to path with an error.
func (f *fleet) refusing(path string, status int, heard bool) {
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasPrefix(r.URL.Path, path) {
			return false
		}
		if heard {
			f.server.ServeHTTP(httptest.NewRecorder(), r)
		}
		http.Error(w, "refused by test", status)
		return true
	}
}

// TestAConflictWhoseCopyFailsKeepsTheFile: the sender's version stays at its name
// until the hub has it, and the next sync ends what this one began.
func TestAConflictWhoseCopyFailsKeepsTheFile(t *testing.T) {
	cases := map[string]struct {
		path   string
		status int
		heard  bool
	}{
		"the upload is refused":          {"/v1/sync/content/", http.StatusConflict, false},
		"the upload gets no answer":      {"/v1/sync/content/", http.StatusNotFound, true},
		"the check afterwards is lost":   {"/v1/sync/verify", http.StatusBadGateway, false},
		"the end of the session is lost": {"/v1/sync/close", http.StatusBadGateway, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.write(t, "plan.txt", "from the laptop")
			laptop.syncs(t)
			desktop.adds(t, "plan.txt", "from the desktop")
			f.refusing(tc.path, tc.status, tc.heard)

			rep, err := SyncNode(context.Background(), desktop.store, desktop.vol, f.node, Options{})
			if err == nil && rep.Status == store.RunStatusSuccess {
				t.Fatal("the sync went through")
			}
			desktop.requireFiles(t, map[string]string{"plan.txt": "from the desktop"})

			f.intercept = nil
			desktop.index(t)
			desktop.sync(t, Options{})
			desktop.syncs(t)
			laptop.syncs(t)
			requireEverywhere(t, map[string]string{"plan.txt": "from the laptop", ownName("plan", "desktop"): "from the desktop"}, f.hub, laptop, desktop)
		})
	}
}

// TestAnEditAfterAnUploadWithoutAnAnswerReplaces: the laptop can't know that the hub
// has its version, edits it once more, and finds it in its own past.
func TestAnEditAfterAnUploadWithoutAnAnswerReplaces(t *testing.T) {
	for name, again := range map[string]bool{"nothing changed since": false, "edited again since": true} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			laptop.adds(t, "plan.txt", "second version")
			f.refusing("/v1/sync/content/", http.StatusNotFound, true)
			if _, err := SyncNode(context.Background(), laptop.store, laptop.vol, f.node, Options{}); err == nil {
				t.Fatal("the sync went through")
			}
			f.intercept = nil
			want := "second version"
			if again {
				want = "third version"
				laptop.write(t, "plan.txt", want)
			}
			laptop.syncs(t)
			desktop.syncs(t)
			requireEverywhere(t, map[string]string{"plan.txt": want}, f.hub, laptop, desktop)
		})
	}
}

// TestACutWhileAFileIsReplaced: the laptop dies after each step of the
// replacement. Whether it scans first or syncs at once, it ends with the later
// version and has lost none.
func TestACutWhileAFileIsReplaced(t *testing.T) {
	const later = "an edit"
	aside := func(t *testing.T, m *machine) {
		t.Helper()
		if err := os.MkdirAll(m.path(HistoryDirName+"/run-99"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(m.path("plan.txt"), m.path(HistoryDirName+"/run-99/plan.txt")); err != nil {
			t.Fatal(err)
		}
	}
	place := func(t *testing.T, m *machine) {
		t.Helper()
		m.write(t, "plan.txt", later)
	}
	record := func(t *testing.T, m *machine) {
		t.Helper()
		peer, err := m.store.GetNodeByName(t.Context(), "hub")
		if err != nil {
			t.Fatal(err)
		}
		agreed := store.AgreedFile{Path: "plan.txt", Blake3: decodedHex(blake3Hex(later))}
		run, err := m.store.BeginIndexRun(t.Context(), m.volumeID(t), true)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.store.RecordFetched(t.Context(), run, store.Peer{NodeID: peer.ID, VolumeID: m.volumeID(t)}, agreed); err != nil {
			t.Fatal(err)
		}
		if err := m.store.FinishRun(t.Context(), run, store.RunStatusAborted, "cut", 0); err != nil {
			t.Fatal(err)
		}
	}
	steps := []struct {
		name string
		do   func(*testing.T, *machine)
	}{{"moved aside", aside}, {"placed", place}, {"recorded", record}}
	for n := range steps {
		for name, scans := range map[string]bool{"then a scan": true, "then a sync": false} {
			t.Run(steps[n].name+", "+name, func(t *testing.T) {
				f, laptop, desktop := pair(t)
				desktop.write(t, "plan.txt", later)
				desktop.syncs(t)
				for _, step := range steps[:n+1] {
					step.do(t, laptop)
				}

				if !scans {
					laptop.sync(t, Options{})
				}
				laptop.syncs(t)

				requireEverywhere(t, map[string]string{"plan.txt": later}, f.hub, laptop, desktop)
				laptop.requireContent(t, HistoryDirName+"/run-99/plan.txt", "plan")
			})
		}
	}
}

// during lets something happen on a machine when its first call to path arrives.
func (f *fleet) during(path string, happens func()) {
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, path) {
			f.intercept = nil
			happens()
		}
		return false
	}
}

// TestAnEditNoScanHasSeenStays, where the hub has a later version of the file.
func TestAnEditNoScanHasSeenStays(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "from the desktop")
	desktop.syncs(t)
	laptop.write(t, "plan.txt", "from the laptop")

	rep := laptop.sync(t, Options{})

	want := []FailedFile{{Object: "plan.txt", Message: errEditedHere.Error()}}
	if !slices.Equal(rep.Fetch.Left, want) || len(rep.Fetch.Replaced) != 0 {
		t.Errorf("left = %+v, replaced = %q, want %+v and none", rep.Fetch.Left, rep.Fetch.Replaced, want)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "from the laptop"})

	laptop.meets(t)
	laptop.syncs(t)
	desktop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "from the desktop", ownName("plan", "laptop"): "from the laptop"}, f.hub, laptop, desktop)
}

// TestAReplacedVersionThatChangesStays: a program which still has the old file open
// writes to it while the laptop asks the hub for that version.
func TestAReplacedVersionThatChangesStays(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.index(t)
	history := fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, laptop.latestRun(t)+1)
	f.during("/v1/sync/held", func() { laptop.write(t, history, "plan, saved late") })

	rep := laptop.sync(t, Options{})

	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit", history: "plan, saved late"})
	if len(rep.Fetch.Kept) != 1 || rep.Fetch.Kept[0].Object != history {
		t.Errorf("kept = %+v, want %s", rep.Fetch.Kept, history)
	}
}

// TestAnEditBesideTheCopyOfAConflictStays: an earlier sync was cut after the hub
// had the laptop's version under its new name. The next one fetches that copy, and
// the laptop's file is edited again before the sync takes it away.
func TestAnEditBesideTheCopyOfAConflictStays(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "from the desktop")
	desktop.syncs(t)
	laptop.adds(t, "plan.txt", "from the laptop")
	f.refusing("/v1/sync/close", http.StatusBadGateway, false)
	if _, err := SyncNode(context.Background(), laptop.store, laptop.vol, f.node, Options{}); err == nil {
		t.Fatal("the sync went through")
	}
	f.during("/v1/sync/close", func() { laptop.write(t, "plan.txt", "from the laptop, once more") })

	rep := laptop.sync(t, Options{})

	if len(rep.NodeConflicts) != 1 || rep.NodeConflicts[0].Renamed || rep.NodeConflicts[0].Why != errEditedHere.Error() {
		t.Errorf("conflicts = %+v, want one that is edited here", rep.NodeConflicts)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "from the laptop, once more", ownName("plan", "laptop"): "from the laptop"})
}

// TestAFileArrivesWhereThisMachineOnceHadAnother that it renamed before any sync. One
// that it had there itself stays gone.
func TestAFileArrivesWhereThisMachineOnceHadAnother(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.adds(t, "shot.png", "of the laptop")
	laptop.adds(t, "gone.png", "on both")
	laptop.adds(t, "gone.png", "on the laptop")
	laptop.remove(t, "gone.png")
	if err := os.Rename(laptop.path("shot.png"), laptop.path("cat.png")); err != nil {
		t.Fatal(err)
	}
	desktop.write(t, "shot.png", "of the desktop")
	desktop.write(t, "gone.png", "on both")
	desktop.syncs(t)

	laptop.syncs(t)

	laptop.requireFiles(t, map[string]string{"plan.txt": "plan", "cat.png": "of the laptop", "shot.png": "of the desktop"})
	f.hub.requireContent(t, "cat.png", "of the laptop")
}

// TestAFileNoScanOfTheHubHasSeenKeepsItsName, and the laptop's gets one of its own,
// whether it has to be sent or the hub has its content elsewhere.
func TestAFileNoScanOfTheHubHasSeenKeepsItsName(t *testing.T) {
	for name, content := range map[string]string{"sent": "of the laptop", "copied": "plan"} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			f.hub.write(t, "list.txt", "of the hub")
			laptop.write(t, "list.txt", content)

			laptop.meets(t)

			f.hub.requireFiles(t, map[string]string{"plan.txt": "plan", "list.txt": "of the hub", ownName("list", "laptop"): content})
			laptop.syncs(t)
			desktop.syncs(t)
			requireEverywhere(t, f.hub.files(t), laptop, desktop)
		})
	}
}

// TestAnEditOfAFileThatCameBackReplacesIt: the hub's index has the file as missing,
// and somebody put the version both machines had back since.
func TestAnEditOfAFileThatCameBackReplacesIt(t *testing.T) {
	f, laptop, _ := pair(t)
	f.hub.remove(t, "plan.txt")
	f.hub.index(t)
	f.hub.write(t, "plan.txt", "plan")
	laptop.write(t, "plan.txt", "an edit")

	laptop.syncs(t)

	if got := f.hub.visible(t); !maps.Equal(got, map[string]string{"plan.txt": "an edit"}) {
		t.Errorf("the hub has %q, want the edit alone", got)
	}
}

// TestAnEditKeepsThePermissions of the file it replaces, here and on the hub.
func TestAnEditKeepsThePermissions(t *testing.T) {
	f, laptop, desktop := pair(t)
	modes := map[*machine]os.FileMode{laptop: 0o755, f.hub: 0o700}
	for m, mode := range modes {
		if err := os.Chmod(m.path("plan.txt"), mode); err != nil {
			t.Fatal(err)
		}
	}
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)

	laptop.syncs(t)

	for m, want := range modes {
		m.requireContent(t, "plan.txt", "an edit")
		if info, err := os.Stat(m.path("plan.txt")); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s has it with %v, %v, want %v", filepath.Base(m.store.Path()), info.Mode().Perm(), err, want)
		}
	}
}

// TestAScanDuringAReplacementListsNoOldVersion which then counts as missing for good.
func TestAScanDuringAReplacementListsNoOldVersion(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	f.during("/v1/sync/held", func() {
		_, err := index.Index(t.Context(), laptop.store, laptop.vol.Path, index.Options{Name: "pics"})
		if err != nil && !errors.Is(err, store.ErrVolumeLocked) && !strings.Contains(err.Error(), "the folder is in use") {
			t.Error(err)
		}
	})

	laptop.syncs(t)
	laptop.index(t)

	missing, err := laptop.store.CountMissingFilesInVolume(t.Context(), laptop.volumeID(t))
	if err != nil || missing != 0 {
		t.Errorf("missing = %d, %v, want none", missing, err)
	}
}

// backUp copies the machine's index. goesBack installs the copy, and scans until
// the run numbers are past the ones used since, as an installed snapshot is.
func (m *machine) backUp(t *testing.T) (goesBack func()) {
	t.Helper()
	at := filepath.Join(t.TempDir(), filepath.Base(m.store.Path()))
	if err := m.store.Backup(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	return func() {
		used := m.latestRun(t)
		s, err := store.Open(at)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.AbortRunningRuns(t.Context(), "installed again"); err != nil {
			t.Fatal(err)
		}
		m.store = s
		m.countPastARestoreOfTheWholeFolder(t, used)
		for m.latestRun(t) <= used {
			m.index(t)
		}
	}
}

// countPastARestoreOfTheWholeFolder takes the clock as the run number, as such a
// restore did when used is far above what this index counts.
func (m *machine) countPastARestoreOfTheWholeFolder(t *testing.T, used int64) {
	t.Helper()
	if used < m.latestRun(t)+1000 {
		return
	}
	v, err := m.store.GetVolumeByName(t.Context(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	run, err := m.store.BeginRestoreRun(t.Context(), v.ID, "hub", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.FinishRun(t.Context(), run, store.RunStatusFailed, "only counts on", 0); err != nil {
		t.Fatal(err)
	}
}

func (m *machine) latestRun(t *testing.T) int64 {
	t.Helper()
	runs, err := m.store.ListRuns(t.Context(), store.ListRunsOpts{Descending: true, Limit: 1})
	if err != nil || len(runs) != 1 {
		t.Fatalf("the latest run = %+v, %v", runs, err)
	}
	return runs[0].ID
}

// TestALaptopWithAnOlderIndex: it agrees on nothing any more. Its old copy of one
// file gives way to the later one, and an edit nobody else has gets a name.
func TestALaptopWithAnOlderIndex(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.write(t, "list.txt", "list")
	laptop.syncs(t)
	goesBack := laptop.backUp(t)
	laptop.write(t, "plan.txt", "plan, edited")
	laptop.write(t, "list.txt", "list, edited")
	laptop.syncs(t)
	laptop.write(t, "plan.txt", "plan")
	laptop.write(t, "list.txt", "list, edited before anybody saw it")
	goesBack()

	rep := laptop.sync(t, Options{})

	if !slices.Equal(rep.NodeBehind, []string{"plan.txt"}) || len(rep.NodeConflicts) != 1 || len(rep.Warnings) != 1 {
		t.Errorf("behind %q, conflicts %+v, warnings %q; want plan.txt behind, a conflict over list.txt and one warning", rep.NodeBehind, rep.NodeConflicts, rep.Warnings)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	requireEverywhere(t, map[string]string{"plan.txt": "plan, edited", "list.txt": "list, edited",
		ownName("list", "laptop"): "list, edited before anybody saw it"}, f.hub, laptop, desktop)
}

// TestAHubWithAnOlderIndex: its older file takes nobody back. Where its folder
// went back too, both versions are kept.
func TestAHubWithAnOlderIndex(t *testing.T) {
	for name, filesToo := range map[string]bool{"the index alone": false, "the index and the files": true} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			goesBack := f.hub.backUp(t)
			laptop.write(t, "plan.txt", "plan, edited")
			laptop.syncs(t)
			desktop.syncs(t)
			want := map[string]string{"plan.txt": "plan, edited"}
			if filesToo {
				if err := os.RemoveAll(f.hub.path(HistoryDirName)); err != nil {
					t.Fatal(err)
				}
				f.hub.write(t, "plan.txt", "plan")
				want = map[string]string{"plan.txt": "plan", ownName("plan", "laptop"): "plan, edited"}
			}
			goesBack()
			f.serve(t)

			rep := laptop.sync(t, Options{})
			if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "is older than their last sync") {
				t.Errorf("warnings = %q, want one about the older index", rep.Warnings)
			}
			for range 2 {
				desktop.index(t)
				desktop.sync(t, Options{})
				laptop.syncs(t)
			}
			desktop.syncs(t)
			requireEverywhere(t, want, f.hub, laptop, desktop)
		})
	}
}

// TestAFileFreedHereStaysAsItIs: an edit elsewhere leaves the offloaded file, whose
// version the hub still has.
func TestAFileFreedHereStaysAsItIs(t *testing.T) {
	f, laptop, desktop := pair(t)
	laptop.syncs(t)
	if got := laptop.offloads(t, false, "plan.txt")["plan.txt"]; got != "offloaded" {
		t.Fatalf("offload = %q", got)
	}
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)

	laptop.syncs(t)

	laptop.requireFiles(t, map[string]string{})
	row, err := laptop.store.GetByPath(t.Context(), laptop.volumeID(t), "plan.txt")
	if err != nil || row.Status != store.StatusOffloaded {
		t.Errorf("the row = %+v, %v, want it offloaded", row, err)
	}
	answers, err := HeldAsker(f.node)(t.Context(), syncproto.HeldRequest{Volume: "pics", Files: []syncproto.HeldFile{{Path: "plan.txt", Blake3Hex: blake3Hex("plan")}}})
	if err != nil || len(answers) != 1 || answers[0].Why != syncproto.HeldWhyMoved {
		t.Errorf("the hub says %+v, %v, want that it has the version elsewhere", answers, err)
	}
}
