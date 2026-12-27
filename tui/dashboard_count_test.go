package tui

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// requiredPeer is a dashboard over a volume of one file that offload would free
// after its push to the required peer nas.
func requiredPeer(t *testing.T) *dashboardModel {
	t.Helper()
	s := openTestStore(t)
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexed, err := index.Index(ctx, s, root, index.Options{Name: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	vol, err := s.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := s.GetOrCreateOriginNode(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := s.BeginSyncRunIfClear(ctx, store.SyncRunSpec{VolumeID: vol.ID, Destination: "nas", PeerNodeID: sql.NullInt64{Int64: peer.ID, Valid: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, id, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, vol.ID, "nas", self.ID, indexed.RunID, store.VerifyMethodPeer, false); err != nil {
		t.Fatal(err)
	}
	return newDashboardModel(s, &config.Config{
		Path:    filepath.Join(t.TempDir(), "config.toml"),
		Volumes: map[string]*config.Volume{"photos": {Name: "photos", Path: root, SyncTo: []string{"nas"}, OffloadRequires: []string{"nas"}}},
		Nodes:   map[string]*config.Node{"nas": {Name: "nas"}},
	})
}

// wantCell fetches the grid and checks the DURABLE cell of nas and the offload
// line above it.
func wantCell(t *testing.T, m *dashboardModel, durable, line string) {
	t.Helper()
	m.Update(m.fetchData()())
	view := m.View()
	column := -1
	for _, row := range strings.Split(view, "\n") {
		if i := strings.Index(row, "DURABLE"); i >= 0 {
			column = i
		} else if fields := strings.Fields(row); column >= 0 && len(fields) > 0 && fields[0] == "nas" {
			if got := strings.Fields(row[column:])[0]; got != durable || !strings.Contains(view, line) {
				t.Fatalf("DURABLE = %q, want %q, and the line %q:\n%s", got, durable, line, view)
			}
			return
		}
	}
	t.Fatalf("no row for nas:\n%s", view)
}

func TestDashboardSaysYesOnlyWithACount(t *testing.T) {
	m := requiredPeer(t)
	wantCell(t, m, "unknown", "offloadable now: no current count")

	count := m.countFiles()
	if m.countFiles() != nil {
		t.Fatal("a second count started while one runs")
	}
	m.Update(count())
	wantCell(t, m, "yes", "(1 files) of")

	m.Update(dashboardCountMsg{err: errors.New("disk on fire")})
	wantCell(t, m, "unknown", "counting the files failed: disk on fire")
}

func TestDashboardDropsACountThatGotOld(t *testing.T) {
	m := requiredPeer(t)
	m.Update(m.countFiles()())
	wantCell(t, m, "yes", "(1 files) of")

	m.countedAt = m.countedAt.Add(-staleAfter)
	wantCell(t, m, "unknown", "offloadable now: no current count")
}

func TestDashboardCountsAgainAfterAPause(t *testing.T) {
	m := requiredPeer(t)
	m.Update(m.countFiles()())
	for range countRefreshTicks - 1 {
		m.Update(tickMsg{})
	}
	if m.counting {
		t.Fatal("counting before the pause is over")
	}
	m.Update(tickMsg{})
	if !m.counting {
		t.Fatal("no count after the pause")
	}
}

// A file freed after its push to a destination that has since left the config.
func TestDashboardNamesAFreedFileWithoutACopy(t *testing.T) {
	m := requiredPeer(t)
	ctx := context.Background()
	vol, err := m.store.GetVolumeByName(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := m.store.LoadVolumeIndex(ctx, vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := m.store.BeginOffloadRunIfClear(ctx, vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(vol.Path, "a")); err != nil {
		t.Fatal(err)
	}
	if err := m.store.MarkOffloaded(ctx, vol.ID, "a", rows["a"].ContentID, run); err != nil {
		t.Fatal(err)
	}
	m.cfg.Nodes = nil

	m.Update(m.countFiles()())
	m.Update(m.fetchData()())

	if view, want := m.View(), "1 freed file has no proven copy at any configured destination or machine (a)"; !strings.Contains(view, want) {
		t.Fatalf("view lacks %q:\n%s", want, view)
	}
}

// indexNewFile adds a file to the folder and indexes it, which is a run that
// starts and ends.
func indexNewFile(t *testing.T, m *dashboardModel) {
	t.Helper()
	root := m.cfg.Volumes["photos"].Path
	if err := os.WriteFile(filepath.Join(root, "b"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Index(context.Background(), m.store, root, index.Options{Name: "photos"}); err != nil {
		t.Fatal(err)
	}
}

func TestDashboardCountsOnTheTickAfterARun(t *testing.T) {
	m := requiredPeer(t)
	m.Update(m.fetchData()())
	m.Update(m.countFiles()())
	m.Update(tickMsg{})
	if m.counting {
		t.Fatal("counting with nothing new")
	}

	indexNewFile(t, m)
	wantCell(t, m, "yes", "(1 files) of")
	_, count := m.Update(tickMsg{})
	if count == nil || !m.counting {
		t.Fatal("no count on the tick after a run")
	}
}

func TestARunSeenDuringACountStartsTheNextOne(t *testing.T) {
	m := requiredPeer(t)
	m.Update(m.fetchData()())
	count := m.countFiles()
	indexNewFile(t, m)
	m.Update(m.fetchData()())
	m.Update(tickMsg{})

	m.Update(count())
	m.Update(tickMsg{})
	if !m.counting {
		t.Fatal("no count after the one the run was seen during")
	}
}

func TestACountLandsWhileAnotherScreenIsUp(t *testing.T) {
	root := newRootModel(openTestStore(t), nil)
	root.dashboard.counting = true
	root.active = screenRuns

	root.Update(dashboardCountMsg{})

	if root.dashboard.counting {
		t.Fatal("the count never landed on the dashboard")
	}
}

// failedRefresh delivers a refresh that ran out of time.
func failedRefresh(m *dashboardModel) string {
	m.Update(dashboardDataMsg{err: context.DeadlineExceeded})
	return m.View()
}

func TestDashboardKeepsTheLastGridForAMinute(t *testing.T) {
	m := requiredPeer(t)
	m.Update(m.countFiles()())
	m.Update(m.fetchData()())

	view := failedRefresh(m)
	if !strings.Contains(view, "dashboard error: context deadline exceeded") || !strings.Contains(view, "DURABLE") {
		t.Fatalf("want the error above the last grid:\n%s", view)
	}
	m.data.asOf = m.data.asOf.Add(-staleAfter)
	if view = failedRefresh(m); strings.Contains(view, "DURABLE") || !strings.Contains(view, "dashboard error") {
		t.Fatalf("want the error alone once the grid is old:\n%s", view)
	}
}

// TestDashboardGridIsAsOldAsItsCount: a grid built from an earlier count stays
// no longer than that count.
func TestDashboardGridIsAsOldAsItsCount(t *testing.T) {
	m := requiredPeer(t)
	m.Update(m.countFiles()())
	m.countedAt = m.countedAt.Add(-staleAfter + time.Second)
	m.Update(m.fetchData()())
	if got := time.Since(m.data.asOf); got < staleAfter-2*time.Second {
		t.Fatalf("grid counts as %v old, want as old as its count", got)
	}
}

func TestDashboardCountsOnItsOwnConnection(t *testing.T) {
	m := requiredPeer(t)
	other := openTestStore(t)
	other.Close()
	m.counter = other
	m.Update(m.countFiles()())
	if m.countErr == nil {
		t.Fatal("the count didn't read the counter store")
	}
	m.Update(m.fetchData()())
	if m.loadErr != nil {
		t.Fatalf("the refresh reads the other store: %v", m.loadErr)
	}
}
