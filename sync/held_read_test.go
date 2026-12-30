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
				if _, err := os.Lstat(laptop.path(HistoryDirName)); stays(rep) != "" || !errors.Is(err, os.ErrNotExist) {
					t.Errorf("warning = %q, history: %v, want neither", stays(rep), err)
				}
				return
			}
			laptop.requireContent(t, history, "plan")
			want := "hub doesn't have this version: " + fmt.Sprintf(tc.kept, replaced)
			if !strings.Contains(stays(rep), "such as "+history+": "+want) {
				t.Errorf("warnings = %q, want %s: %s", rep.Warnings, history, want)
			}
		})
	}
}

// stays is what the report says of the old files which have waited and stay.
func stays(rep Report) string {
	for _, w := range rep.Warnings {
		if strings.Contains(w, "and stay") {
			return w
		}
	}
	return ""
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

// TestAVersionListedWhileTheNewOneArrivesStays.
func TestAVersionListedWhileTheNewOneArrivesStays(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.index(t)
	f.during("/v1/sync/fetch", func() { laptop.adds(t, "plan.txt", "from the laptop") })

	rep := laptop.sync(t, Options{})

	if want := []FailedFile{{Object: "plan.txt", Message: errListedSince.Error()}}; !slices.Equal(rep.Fetch.Left, want) {
		t.Errorf("left = %+v, want %+v", rep.Fetch.Left, want)
	}
	if !slices.Contains(slices.Collect(maps.Values(laptop.files(t))), "from the laptop") {
		t.Errorf("the laptop has %q, want its own edit", laptop.files(t))
	}
}

// TestTheFolderIsHeldWhileAFileIsSetAside, so that no index run finds neither the
// old version nor the new one and takes the file for deleted.
func TestTheFolderIsHeldWhileAFileIsSetAside(t *testing.T) {
	_, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.index(t)
	volumeID, looked := laptop.volumeID(t), 0
	beforeRename = func() {
		looked++
		if folder, err := laptop.store.LockVolume(volumeID); err == nil {
			_ = folder.Close()
			t.Error("the folder was free at the rename")
		}
	}
	defer func() { beforeRename = func() {} }()

	laptop.sync(t, Options{})

	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit"})
	if looked == 0 {
		t.Error("nothing was set aside")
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
	fetch := slowReader(t, laptop)
	if err := fetch.run(); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	laptop.index(t)
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/held" {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return true
	}

	fetch.settleWaiting(0)

	history := fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, fetch.report.RunID)
	if got := stays(*fetch.report); !strings.Contains(got, history) || !strings.Contains(got, "deadline") {
		t.Errorf("warnings = %q, want the replaced version and the deadline", fetch.report.Warnings)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit", "list.txt": "a list", history: "plan"})
}

// TestAReplacedVersionThatChangesStays: a program which still has the old file open
// writes to it while the hub reads its copy.
func TestAReplacedVersionThatChangesStays(t *testing.T) {
	f, laptop, desktop := pair(t)
	desktop.write(t, "plan.txt", "an edit")
	desktop.syncs(t)
	laptop.index(t)
	var history string
	f.during("/v1/sync/held", func() {
		history = fmt.Sprintf("%s/run-%d/plan.txt", HistoryDirName, laptop.lastRun(t, false).ID)
		laptop.write(t, history, "plan, saved late")
	})

	laptop.sync(t, Options{})

	laptop.requireFiles(t, map[string]string{"plan.txt": "an edit", history: "plan, saved late"})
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
			if (stays(rep) != "") != damaged {
				t.Errorf("warnings = %q, want one: %v", rep.Warnings, damaged)
			}
		})
	}
}
