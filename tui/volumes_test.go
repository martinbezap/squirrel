package tui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/mbertschler/squirrel/store"
)

func TestVolumesNameAnIndexWhichIsNotComplete(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "tui.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	v, err := s.CreateVolume(ctx, "docs", t.TempDir())
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	m := newVolumesModel(s)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	for _, step := range []struct{ status, want string }{
		{store.RunStatusFailed, "failing"},
		{store.RunStatusPartial, "incomplete"},
		{store.RunStatusFailed, "failing"},
		{store.RunStatusSuccess, "✓"},
	} {
		id, err := s.BeginIndexRun(ctx, v.ID, true)
		if err != nil {
			t.Fatalf("BeginIndexRun: %v", err)
		}
		if err := s.FinishRun(ctx, id, step.status, "", 0); err != nil {
			t.Fatalf("FinishRun: %v", err)
		}
		m.Update(m.fetch()())
		if got := m.formatIndex(v.ID, time.Now()); !strings.Contains(got, step.want) {
			t.Errorf("after a %s run: %q, want %q", step.status, got, step.want)
		}
	}
}
