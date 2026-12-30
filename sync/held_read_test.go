package sync

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/index"
)

// damage gives a file other bytes under the same size and time.
func (m *machine) damage(t *testing.T, rel string) {
	t.Helper()
	info, err := os.Stat(m.path(rel))
	if err != nil {
		t.Fatal(err)
	}
	m.write(t, rel, strings.Repeat("#", int(info.Size())))
	if err := os.Chtimes(m.path(rel), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// replacedOnHub is where the hub keeps the version of plan.txt before the last one.
func (f *fleet) replacedOnHub(t *testing.T) string {
	t.Helper()
	for rel := range f.hub.files(t) {
		if strings.HasPrefix(rel, HistoryDirName+"/") && strings.HasSuffix(rel, "/plan.txt") {
			return rel
		}
	}
	t.Fatal("the hub has no replaced version of plan.txt")
	return ""
}

// TestAReplacedVersionLeavesOnlyOnceTheHubReadIt: the desktop's edit moved the
// version before to the hub's history, and the laptop still has that one too.
func TestAReplacedVersionLeavesOnlyOnceTheHubReadIt(t *testing.T) {
	cases := map[string]struct {
		change func(t *testing.T, hub *machine, replaced string)
		kept   string
	}{
		"good": {func(*testing.T, *machine, string) {}, ""},
		"damaged": {func(t *testing.T, hub *machine, replaced string) {
			hub.damage(t, replaced)
		}, "%s: the file is damaged"},
		"unreadable": {func(t *testing.T, hub *machine, replaced string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			if err := os.Chmod(hub.path(replaced), 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(hub.path(replaced), 0o644) })
		}, "%s: it can't read the file"},
		"damaged beside a good copy": {func(t *testing.T, hub *machine, replaced string) {
			hub.adds(t, "copies/plan.txt", "plan")
			hub.damage(t, replaced)
		}, ""},
		"good beside a damaged copy": {func(t *testing.T, hub *machine, _ string) {
			hub.adds(t, "copies/plan.txt", "plan")
			hub.damage(t, "copies/plan.txt")
		}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			desktop.write(t, "plan.txt", "an edit")
			desktop.syncs(t)
			replaced := f.replacedOnHub(t)
			tc.change(t, f.hub, replaced)
			laptop.index(t)

			rep := laptop.sync(t, Options{})

			laptop.requireContent(t, "plan.txt", "an edit")
			history := fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, rep.RunID)
			if tc.kept == "" {
				if _, err := os.Lstat(laptop.path(HistoryDirName)); len(rep.Fetch.Kept) != 0 || !errors.Is(err, os.ErrNotExist) {
					t.Errorf("kept = %+v, history: %v, want neither", rep.Fetch.Kept, err)
				}
				return
			}
			laptop.requireContent(t, history, "plan")
			want := "hub doesn't have this version: " + fmt.Sprintf(tc.kept, replaced)
			if len(rep.Fetch.Kept) != 1 || rep.Fetch.Kept[0].Object != history || !strings.HasPrefix(rep.Fetch.Kept[0].Message, want) {
				t.Errorf("kept = %+v, want %s: %s", rep.Fetch.Kept, history, want)
			}
		})
	}
}

// TestNothingWaitsWhileTheHubReads a large file: the laptop can be indexed, and
// another machine can sync.
func TestNothingWaitsWhileTheHubReads(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.index(t)
	f.during("/v1/sync/held", func() {
		if _, err := index.Index(t.Context(), laptop.store, laptop.vol.Path, index.Options{Name: "pics"}); err != nil {
			t.Errorf("index on the laptop: %v", err)
		}
		desktop.adds(t, "list.txt", "a list")
		desktop.sync(t, Options{})
	})

	laptop.sync(t, Options{})

	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit"})
	f.hub.requireContent(t, "list.txt", "a list")
}

// TestAVersionListedWhileTheHubReadsStays: the hub was asked for the version before.
func TestAVersionListedWhileTheHubReadsStays(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.index(t)
	f.during("/v1/sync/held", func() { laptop.adds(t, "plan.txt", "from the laptop") })

	rep := laptop.sync(t, Options{})

	if want := []FailedFile{{Object: "plan.txt", Message: errListedSince.Error()}}; !slices.Equal(rep.Fetch.Left, want) {
		t.Errorf("left = %+v, want %+v", rep.Fetch.Left, want)
	}
	if !slices.Contains(slices.Collect(maps.Values(laptop.files(t))), "from the laptop") {
		t.Errorf("the laptop has %q, want its own edit", laptop.files(t))
	}
}

// TestNobodyGetsTheFolderWhileAReplacedVersionIsAside, so that no index run lists it.
func TestNobodyGetsTheFolderWhileAReplacedVersionIsAside(t *testing.T) {
	f := newFleet(t)
	laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
	laptop.write(t, "plan.txt", strings.Repeat("plan", 8<<20))
	laptop.syncs(t)
	desktop.syncs(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.index(t)
	aside := laptop.path(fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, laptop.latestRun(t)+1))
	volumeID, ended, watched := laptop.volumeID(t), make(chan struct{}), make(chan bool)
	go func() {
		seen := false
		defer func() { watched <- seen }()
		for {
			select {
			case <-ended:
				return
			default:
			}
			if _, err := os.Lstat(aside); err != nil {
				continue
			}
			seen = true
			folder, err := laptop.store.LockVolume(volumeID)
			if err != nil {
				continue
			}
			if _, err := os.Lstat(aside); err == nil {
				t.Error("the folder was free while the replaced version was aside")
			}
			_ = folder.Close()
		}
	}()

	laptop.sync(t, Options{})

	close(ended)
	seen := <-watched
	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit"})
	if !seen {
		t.Skip("this machine was too busy to look while the replaced version was aside")
	}
}

// slowReader is a sync of laptop's folder whose patience with the hub is short.
func slowReader(t *testing.T, laptop *machine) *nodeFetch {
	t.Helper()
	d := &nodeSyncDriver{ctx: t.Context(), store: laptop.store, vol: laptop.vol, volID: laptop.volumeID(t),
		node: laptop.fleet.node, client: newNodeClient(laptop.fleet.node), report: &Report{Destination: "hub"}}
	d.client.stallTimeout = 300 * time.Millisecond
	if err := d.beginRun(); err != nil {
		t.Fatal(err)
	}
	f := &nodeFetch{nodeSyncDriver: d, names: newFolderNames(laptop.vol.Path)}
	f.placer = restorePlacer{target: laptop.vol.Path, runID: d.report.RunID, landed: map[string]string{}}
	return f
}

// TestAHubThatReadsForTooLong costs nothing but the room of the replaced version.
func TestAHubThatReadsForTooLong(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.write(t, "list.txt", "a list")
	desktop.syncs(t)
	laptop.index(t)
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/held" {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return true
	}
	fetch := slowReader(t, laptop)

	if err := fetch.run(); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	got := fetch.report.Fetch
	if len(got.Failed) != 0 || !slices.Equal(got.Taken, []string{"list.txt"}) || len(got.Kept) != 1 || !strings.Contains(got.Kept[0].Message, "deadline") {
		t.Errorf("fetch = %+v, want list.txt taken and the replaced version kept", got)
	}
	laptop.requireContent(t, "plan.txt", "an edit")
	laptop.requireContent(t, got.Kept[0].Object, "plan")
}

// TestAReplacedVersionThatChangesStays: a program which still has the old file open
// writes to it after the hub answered.
func TestAReplacedVersionThatChangesStays(t *testing.T) {
	_, laptop, _ := pair(t)
	row, err := laptop.store.GetByPath(t.Context(), laptop.volumeID(t), "plan.txt")
	if err != nil {
		t.Fatal(err)
	}
	fetch := slowReader(t, laptop)
	aside, err := fetch.setAside("plan.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aside, []byte("plan, saved late"), 0o644); err != nil {
		t.Fatal(err)
	}

	fetch.dropAside(aside, row, nil)

	history := fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, fetch.report.RunID)
	laptop.requireFiles(t, map[string]string{history: "plan, saved late"})
	if kept := fetch.report.Fetch.Kept; len(kept) != 1 || kept[0].Object != history {
		t.Errorf("kept = %+v, want %s", kept, history)
	}
}

// TestOffloadStillAsksWithoutARead: the hub answers by the size and the time of its
// file.
func TestOffloadStillAsksWithoutARead(t *testing.T) {
	f, laptop, _ := pair(t)
	f.hub.damage(t, "plan.txt")
	if got := laptop.offloads(t, false, "plan.txt")["plan.txt"]; got != "offloaded" {
		t.Errorf("offload = %q", got)
	}
}

// TestTheCopyOfAConflictLeavesOnlyOnceTheHubReadIt: an earlier sync was cut, so the
// laptop has fetched its own version under the new name and has it at the old one too.
func TestTheCopyOfAConflictLeavesOnlyOnceTheHubReadIt(t *testing.T) {
	for name, damaged := range map[string]bool{"good": false, "damaged": true} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop := pair(t)
			desktop.write(t, "plan.txt", "from the desktop")
			desktop.syncs(t)
			laptop.adds(t, "plan.txt", "from the laptop")
			f.refusing("/v1/sync/close", http.StatusBadGateway, false)
			if _, err := SyncNode(t.Context(), laptop.store, laptop.vol, f.node, Options{}); err == nil {
				t.Fatal("the sync went through")
			}
			f.during("/v1/sync/close", func() {
				if damaged {
					f.hub.damage(t, ownName("plan", "laptop"))
				}
			})

			rep := laptop.sync(t, Options{})

			want := map[string]string{ownName("plan", "laptop"): "from the laptop"}
			if damaged {
				want[fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, rep.RunID)] = "from the laptop"
			}
			laptop.requireFiles(t, want)
			if len(rep.Fetch.Kept) != len(want)-1 {
				t.Errorf("kept = %+v, want %d", rep.Fetch.Kept, len(want)-1)
			}
		})
	}
}
