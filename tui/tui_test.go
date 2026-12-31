package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// TestNewRootModelInitProducesCmd exercises the construction path end to
// end and checks Init produces a non-nil command batch. It's a smoke test
// — no terminal is attached so we can't drive Update interactively — but
// it catches "Run nil-dereferences on boot" regressions cheaply.
func TestNewRootModelInitProducesCmd(t *testing.T) {
	s := openTestStore(t)
	root := newRootModel(s, nil)
	if root == nil {
		t.Fatal("newRootModel returned nil")
	}
	if cmd := root.Init(); cmd == nil {
		t.Fatal("rootModel.Init returned nil cmd — at minimum the tick should be armed")
	}
}

// Compile-time guard that the screen models implement tea.Model. If a
// future refactor changes the signature on one of them, the build fails
// here instead of at runtime via a panic from the root delegate.
var (
	_ tea.Model = (*rootModel)(nil)
	_ tea.Model = (*dashboardModel)(nil)
	_ tea.Model = (*runsModel)(nil)
	_ tea.Model = (*volumesModel)(nil)
	_ tea.Model = (*browseModel)(nil)
)
