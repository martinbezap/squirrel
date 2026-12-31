package tui

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/mbertschler/squirrel/store"
)

// TestDestinationCell covers the F18 direction arrow in the runs table:
// bucket rows render the plain name, peer rows prefix the initiation arrow
// (→ outbound / ← inbound, keyed off runs.shallow).
func TestDestinationCell(t *testing.T) {
	bucket := store.Run{Destination: sql.NullString{String: "s3archive", Valid: true}}
	if got := destinationCell(bucket); got != "s3archive" {
		t.Errorf("bucket cell = %q, want %q", got, "s3archive")
	}
	outbound := store.Run{
		Destination: sql.NullString{String: "htpc", Valid: true},
		PeerNodeID:  sql.NullInt64{Int64: 3, Valid: true},
		Shallow:     sql.NullBool{Valid: true},
	}
	if got := destinationCell(outbound); got != "→ htpc" {
		t.Errorf("outbound cell = %q, want %q", got, "→ htpc")
	}
	inbound := store.Run{
		Destination: sql.NullString{String: "laptop", Valid: true},
		PeerNodeID:  sql.NullInt64{Int64: 4, Valid: true},
	}
	if got := destinationCell(inbound); got != "← laptop" {
		t.Errorf("inbound cell = %q, want %q", got, "← laptop")
	}
}

// TestApplyFilterFoldsBucketNoOps covers the F19 fold now that it keys on
// runs.changed_count (#182): consecutive bucket pushes that transferred
// nothing collapse behind one marker even though their file_count counts
// the whole volume, while the push that moved content stays on screen.
func TestApplyFilterFoldsBucketNoOps(t *testing.T) {
	bucketRun := func(id, changed int64) store.Run {
		return store.Run{
			ID:           id,
			Kind:         store.RunKindSync,
			Destination:  sql.NullString{String: "s3archive", Valid: true},
			Status:       store.RunStatusSuccess,
			FileCount:    42,
			ChangedCount: sql.NullInt64{Int64: changed, Valid: true},
		}
	}
	m := newRunsModel(nil)
	m.resizeColumns()
	m.rows = []store.Run{bucketRun(4, 0), bucketRun(3, 0), bucketRun(2, 3), bucketRun(1, 0)}
	m.applyFilter()

	if m.foldedCount != 2 {
		t.Errorf("foldedCount = %d, want 2 (the pair of in-sync pushes)", m.foldedCount)
	}
	// Marker, the run that moved content, the lone trailing no-op.
	if len(m.displayRuns) != 3 {
		t.Fatalf("displayed %d rows, want 3: %+v", len(m.displayRuns), m.displayRuns)
	}
	if m.displayRuns[0] != nil {
		t.Errorf("row 0 should be the fold marker, got run %+v", m.displayRuns[0])
	}
	if m.displayRuns[1] == nil || m.displayRuns[1].ID != 2 {
		t.Errorf("row 1 should be run 2 (transferred 3 files), got %+v", m.displayRuns[1])
	}
	if m.displayRuns[2] == nil || m.displayRuns[2].ID != 1 {
		t.Errorf("row 2 should be the lone no-op run 1, got %+v", m.displayRuns[2])
	}
}

// TestApplyFilterKeepsPreV28NoOps covers the fallback: history written
// before changed_count existed keeps its conservative rendering, so a pair
// of bucket pushes with a non-zero file_count and no changed count stays
// visible rather than folding on a guess.
func TestApplyFilterKeepsPreV28NoOps(t *testing.T) {
	legacy := func(id int64) store.Run {
		return store.Run{
			ID:          id,
			Kind:        store.RunKindSync,
			Destination: sql.NullString{String: "s3archive", Valid: true},
			Status:      store.RunStatusSuccess,
			FileCount:   42,
		}
	}
	m := newRunsModel(nil)
	m.resizeColumns()
	m.rows = []store.Run{legacy(2), legacy(1)}
	m.applyFilter()

	if m.foldedCount != 0 {
		t.Errorf("foldedCount = %d, want 0 — unknown changed counts must not fold", m.foldedCount)
	}
	if len(m.displayRuns) != 2 {
		t.Errorf("displayed %d rows, want both runs", len(m.displayRuns))
	}
}

// TestRunsNamesTheBackupTheIndexCameFrom: the line stands under the table
// whatever the filter and the fold are, and a terminal narrower than the table
// keeps it on the screen together with the tabs and the footer.
func TestRunsNamesTheBackupTheIndexCameFrom(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	vol, err := s.GetOrCreateVolume(ctx, "/srv/photos")
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		id, err := s.BeginIndexRun(ctx, vol.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(ctx, id, store.RunStatusSuccess, "", 1); err != nil {
			t.Fatal(err)
		}
	}
	page := func(s *store.Store, key string) string {
		m := newRootModel(s, nil)
		m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
		m.active = screenRuns
		m.runs.Update(m.runs.fetch()())
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
		return m.View()
	}
	if got := page(s, "A"); strings.Contains(got, "index restored") {
		t.Fatalf("an index that was never restored says so:\n%s", got)
	}

	backup, installed := filepath.Join(t.TempDir(), "copy.db"), filepath.Join(t.TempDir(), "installed.db")
	if err := s.Backup(ctx, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareSnapshotInstall(ctx, backup, installed, "snapshot=copy.db"); err != nil {
		t.Fatal(err)
	}
	restored, err := store.Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	for _, key := range []string{"A", "f", "i", "r"} {
		got := page(restored, key)
		for _, want := range []string{"index restored from the backup file copy.db (run ", "Dashboard", "q quit"} {
			if !strings.Contains(got, want) {
				t.Errorf("key %q: %q is missing:\n%s", key, want, got)
			}
		}
		if height := lipgloss.Height(got); height > 24 {
			t.Errorf("key %q: the page has %d lines on a screen of 24:\n%s", key, height, got)
		}
	}
}

// TestDetailOfADeadRunIsNotStillRunning: a run that is shown as aborted before
// its end is recorded has no end, and doesn't count on.
func TestDetailOfADeadRunIsNotStillRunning(t *testing.T) {
	m := &runsModel{}
	for status, want := range map[string]bool{store.RunStatusRunning: true, store.RunStatusAborted: false} {
		detail := m.renderDetail(store.Run{ID: 1, Kind: store.RunKindRestore, Status: status})
		if got := strings.Contains(detail, "still running") || strings.Contains(detail, "Elapsed"); got != want {
			t.Errorf("%s run counts on = %v, want %v:\n%s", status, got, want, detail)
		}
	}
}
