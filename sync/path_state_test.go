package sync

import (
	"context"
	"testing"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/store"
)

// stateOf is what rel is between the machine and the hub.
func (m *machine) stateOf(t *testing.T, rel string) deletions.State {
	t.Helper()
	vol := m.volumeID(t)
	hub, err := m.store.GetNodeByName(t.Context(), "hub")
	if err != nil {
		t.Fatal(err)
	}
	agreed, err := m.store.GetAgreed(t.Context(), store.Peer{NodeID: hub.ID, VolumeID: vol}, rel)
	if err != nil {
		t.Fatal(err)
	}
	row, err := m.store.GetByPath(t.Context(), vol, rel)
	if err != nil && !store.IsNotFound(err) {
		t.Fatal(err)
	}
	return deletions.StateOf(row.Status, agreed)
}

// TestWhatASyncAndARestoreDoInEveryState brings the film of a laptop into each
// state that a path has between two machines, and then has the laptop either sync
// or restore its folder.
func TestWhatASyncAndARestoreDoInEveryState(t *testing.T) {
	gone := func(t *testing.T, _ *fleet, laptop, _ *machine) {
		laptop.remove(t, copiedFilm)
		laptop.index(t)
	}
	deleted := func(t *testing.T, _ *fleet, laptop, _ *machine) {
		laptop.remove(t, copiedFilm)
		laptop.syncs(t)
	}
	freed := func(t *testing.T, _ *fleet, laptop, _ *machine) { laptop.frees(t, copiedFilm) }
	cases := []struct {
		name  string
		bring func(t *testing.T, f *fleet, laptop, desktop *machine)
		state deletions.State
		// afterSync are the hub and the laptop which have the film after a sync, and
		// afterRestore is set where a restore leaves the laptop with it.
		hubAfterSync, laptopAfterSync, laptopAfterRestore bool
	}{
		{"never shared", func(t *testing.T, f *fleet, laptop, _ *machine) {
			f.hub.remove(t, copiedFilm)
			f.hub.index(t)
			laptop.forgets(t)
		}, deletions.Unshared, true, true, true},
		{"shared", func(*testing.T, *fleet, *machine, *machine) {}, deletions.Shared, true, true, true},
		{"gone here, not told", gone, deletions.Untold, false, false, false},
		{"told without an answer", func(t *testing.T, f *fleet, laptop, desktop *machine) {
			gone(t, f, laptop, desktop)
			f.losesAnswer("/v1/sync/plan/")
			_, _ = SyncNode(context.Background(), laptop.store, laptop.vol, f.node, Options{})
			f.intercept = nil
		}, deletions.Told, false, false, false},
		{"deleted here by a sync, not told", func(t *testing.T, _ *fleet, laptop, _ *machine) {
			laptop.receivesDeletion(t, copiedFilm)
		}, deletions.Untold, false, false, false},
		{"deleted", deleted, deletions.Deleted, false, false, false},
		{"freed here", freed, deletions.Freed, true, false, true},
		{"freed here, deleted elsewhere", func(t *testing.T, f *fleet, laptop, desktop *machine) {
			freed(t, f, laptop, desktop)
			desktop.remove(t, copiedFilm)
			desktop.syncs(t)
			laptop.syncs(t)
		}, deletions.FreedAndDeleted, false, false, false},
		{"put back", func(t *testing.T, f *fleet, laptop, desktop *machine) {
			deleted(t, f, laptop, desktop)
			laptop.write(t, copiedFilm, "a film")
			laptop.index(t)
		}, deletions.PutBack, true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, laptop, desktop := withFilmAndSong(t)
			tc.bring(t, f, laptop, desktop)
			if got := laptop.stateOf(t, copiedFilm); got != tc.state {
				t.Fatalf("state = %d, want %d", got, tc.state)
			}
			laptop.index(t)
			laptop.sync(t, Options{})
			requireFilm(t, "the hub after a sync", f.hub, tc.hubAfterSync)
			requireFilm(t, "the laptop after a sync", laptop, tc.laptopAfterSync)

			f, laptop, desktop = withFilmAndSong(t)
			tc.bring(t, f, laptop, desktop)
			if _, err := laptop.restores(t, RestoreOptions{}); err != nil {
				t.Fatal(err)
			}
			requireFilm(t, "the laptop after a restore", laptop, tc.laptopAfterRestore)
		})
	}
}

// receivesDeletion does what a sync to the machine does with a file that was deleted
// on the sending one.
func (m *machine) receivesDeletion(t *testing.T, rel string) {
	t.Helper()
	ctx, vol := t.Context(), m.volumeID(t)
	row, err := m.store.GetByPath(ctx, vol, rel)
	if err != nil {
		t.Fatal(err)
	}
	run, err := m.store.BeginRun(ctx, store.RunKindSync, vol, "usb")
	if err != nil {
		t.Fatal(err)
	}
	m.remove(t, rel)
	err = m.store.SupersedeLivePath(ctx, vol, run, rel)
	if err == nil {
		err = m.store.MarkDeleted(ctx, vol, run, store.AgreedFile{Path: rel, Blake3: row.Blake3})
	}
	if err == nil {
		err = m.store.FinishRun(ctx, run, store.RunStatusSuccess, "", 1)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// forgets drops what the machine agreed on, as after its index went back.
func (m *machine) forgets(t *testing.T) {
	t.Helper()
	if err := m.store.ForgetSharedState(t.Context(), m.volumeID(t)); err != nil {
		t.Fatal(err)
	}
}

func requireFilm(t *testing.T, who string, m *machine, want bool) {
	t.Helper()
	if _, has := m.visible(t)[copiedFilm]; has != want {
		t.Errorf("%s has the film: %v, want %v", who, has, want)
	}
}
