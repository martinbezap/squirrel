package offload

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// heldBeforeUnlink runs while once, when an offload is between the record of
// its first file and the deletion.
func heldBeforeUnlink(t *testing.T, while func()) {
	t.Helper()
	was, held := beforeUnlink, false
	beforeUnlink = func() {
		if !held {
			held = true
			while()
		}
	}
	t.Cleanup(func() { beforeUnlink = was })
}

// TestAgentStartLeavesAWorkingOffloadItsRecord: an agent starts and an index is
// run while an offload is stopped between a record and its deletion. Every file
// ends on disk and present, or gone and offloaded.
func TestAgentStartLeavesAWorkingOffloadItsRecord(t *testing.T) {
	m := newMirrored(t)
	ctx := context.Background()
	heldBeforeUnlink(t, func() {
		reaped, err := m.s.AbortRunningRuns(ctx, "an agent started")
		if err != nil || len(reaped.Aborted) != 0 || len(reaped.Offloading) != 1 {
			t.Errorf("agent start = %+v, %v; want the offload left alone", reaped, err)
		}
		if _, err := index.Index(ctx, m.s, m.root, index.Options{Name: volName}); err == nil {
			t.Error("an index ran while the offload works")
		}
	})

	if _, err := Offload(ctx, m.s, m.root, m.opts); err != nil {
		t.Errorf("Offload: %v", err)
	}
	indexVolume(t, m.s, m.root)
	for _, name := range []string{"a", "b", "c"} {
		_, err := os.Lstat(filepath.Join(m.root, name))
		want := store.StatusPresent
		if errors.Is(err, fs.ErrNotExist) {
			want = store.StatusOffloaded
		}
		if got := m.status(t, name); got != want {
			t.Errorf("%s is recorded %q, want %q", name, got, want)
		}
	}
}
