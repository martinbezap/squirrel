package deletions

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// fixture is a volume of which a machine and its hub both had some files.
type fixture struct {
	*store.Store
	root string
	peer store.Peer
	run  int64
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	root := t.TempDir()
	vol, err := s.CreateVolume(t.Context(), "pics", root)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := s.CreateNode(t.Context(), "hub", "peer://hub")
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := s.BeginSyncRunIfClear(t.Context(), store.SyncRunSpec{VolumeID: vol.ID, Destination: "hub",
		PeerNodeID: sql.NullInt64{Int64: hub.ID, Valid: true}})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{Store: s, root: root, peer: store.Peer{NodeID: hub.ID, VolumeID: vol.ID}, run: run}
}

func (f fixture) lists(t *testing.T, status string, paths ...string) {
	t.Helper()
	var agreed []store.AgreedFile
	for _, rel := range paths {
		digest := bytes.Repeat([]byte{0}, 32)
		copy(digest, rel)
		if err := f.Upsert(t.Context(), store.FileRow{VolumeID: f.peer.VolumeID, Path: rel, Blake3: digest, SizeBytes: 1, MtimeNs: 1,
			Status: status, FirstSeenRunID: f.run, LastSeenRunID: f.run, IndexedAtNs: 1}, nil); err != nil {
			t.Fatal(err)
		}
		agreed = append(agreed, store.AgreedFile{Path: rel, Blake3: digest})
	}
	if err := f.Agree(t.Context(), f.peer, agreed); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) requireFound(t *testing.T, confirmed bool, ready, waiting []string) {
	t.Helper()
	found, err := Find(t.Context(), f.Store, f.root, f.peer, pathselect.Mode{Name: pathselect.ModeMutable}, confirmed)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(found.Ready); !slices.Equal(got, ready) {
		t.Errorf("ready = %q, want %q", got, ready)
	}
	if got := paths(found.Waiting); !slices.Equal(got, waiting) || (found.Why == "") != (len(waiting) == 0) {
		t.Errorf("waiting = %q because %q, want %q", got, found.Why, waiting)
	}
}

func paths(files []store.GoneFile) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.Path)
	}
	slices.Sort(out)
	return out
}

func numbered(folder string, n int) []string {
	var out []string
	for i := range n {
		out = append(out, fmt.Sprintf("%s/%03d", folder, i))
	}
	return out
}

// TestWhatIsNoDeletion: only a file whose name is free, in a folder that is still
// one, was deleted.
func TestWhatIsNoDeletion(t *testing.T) {
	cases := map[string]struct {
		gone    string
		onDisk  func(t *testing.T, f fixture)
		deleted bool
	}{
		"nothing is at the path": {"trips/a", func(t *testing.T, f fixture) { makeFolder(t, filepath.Join(f.root, "trips")) }, true},
		"its folder is gone":     {"trips/2026/a", func(*testing.T, fixture) {}, true},
		"another spelling":       {"trips/a", func(t *testing.T, f fixture) { writeFiles(t, f.root, "trips/A") }, true},
		"the file is back":       {"trips/a", func(t *testing.T, f fixture) { writeFiles(t, f.root, "trips/a") }, false},
		"a link has its name": {"trips/a", func(t *testing.T, f fixture) {
			makeFolder(t, filepath.Join(f.root, "trips"))
			link(t, f, "trips/a")
		}, false},
		"its folder is a link":   {"trips/a", func(t *testing.T, f fixture) { link(t, f, "trips") }, false},
		"its folder is a file":   {"trips/a", func(t *testing.T, f fixture) { writeFiles(t, f.root, "trips") }, false},
		"a folder nobody listed": {"trips", func(t *testing.T, f fixture) { writeFiles(t, f.root, "trips/new") }, false},
		"a folder with listed files": {"trips", func(t *testing.T, f fixture) {
			writeFiles(t, f.root, "trips/new")
			f.lists(t, store.StatusPresent, "trips/new")
		}, true},
		"a folder that can't be read": {"trips/a", func(t *testing.T, f fixture) {
			makeFolder(t, filepath.Join(f.root, "trips"))
			if err := os.Chmod(filepath.Join(f.root, "trips"), 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(f.root, "trips"), 0o755) })
		}, false},
		"the volume's folder is away": {"trips/a", func(t *testing.T, f fixture) {
			if err := os.RemoveAll(f.root); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.lists(t, store.StatusMissing, c.gone)
			c.onDisk(t, f)
			var want []string
			if c.deleted {
				want = []string{c.gone}
			}
			f.requireFound(t, false, want, nil)
			f.requireFound(t, true, want, nil)
		})
	}
}

func link(t *testing.T, f fixture, rel string) {
	t.Helper()
	if err := os.Symlink(t.TempDir(), filepath.Join(f.root, rel)); err != nil {
		t.Fatal(err)
	}
}

// TestAMachineThatReceivesSyncsDeletesNothing.
func TestAMachineThatReceivesSyncsDeletesNothing(t *testing.T) {
	f := newFixture(t)
	f.lists(t, store.StatusMissing, "a")
	if _, err := f.BeginPeerSyncRun(t.Context(), f.peer.VolumeID, f.peer.NodeID, 5, "hub"); err != nil {
		t.Fatal(err)
	}
	f.requireFound(t, true, nil, nil)
}

// TestAFolderWithAnUnfinishedRestoreHasNoDeletions: what isn't there may not be
// restored yet.
func TestAFolderWithAnUnfinishedRestoreHasNoDeletions(t *testing.T) {
	f := newFixture(t)
	f.lists(t, store.StatusMissing, "a")
	if err := volmark.Write(f.root, volmark.Marker{Volume: "pics", UnfinishedRestore: "hub"}); err != nil {
		t.Fatal(err)
	}
	f.requireFound(t, true, nil, nil)
	if err := volmark.SetUnfinishedRestore(f.root, ""); err != nil {
		t.Fatal(err)
	}
	f.requireFound(t, true, []string{"a"}, nil)
}

func TestDeletionsWaitAboveBothNumbers(t *testing.T) {
	for _, c := range []struct {
		gone, here int
		waits      bool
	}{{20, 0, false}, {21, 189, false}, {21, 188, true}, {21, 0, true}, {30, 70, true}, {30, 300, false}} {
		t.Run(fmt.Sprintf("%d of %d", c.gone, c.gone+c.here), func(t *testing.T) {
			f := newFixture(t)
			gone := numbered("gone", c.gone)
			f.lists(t, store.StatusMissing, gone...)
			f.lists(t, store.StatusPresent, numbered("here", c.here)...)
			writeFiles(t, f.root, "gone/not listed")
			if c.waits {
				f.requireFound(t, false, nil, gone)
			} else {
				f.requireFound(t, false, gone, nil)
			}
			f.requireFound(t, true, gone, nil)
		})
	}
}

// TestDeletionsBelowAnEmptyFolderWait, and the others don't. The folder that counts
// is the nearest one left.
func TestDeletionsBelowAnEmptyFolderWait(t *testing.T) {
	f := newFixture(t)
	films, single := numbered("disk/films", 21), numbered("one", 20)
	f.lists(t, store.StatusMissing, films...)
	f.lists(t, store.StatusMissing, single...)
	f.lists(t, store.StatusPresent, numbered("here", 500)...)
	makeFolder(t, filepath.Join(f.root, "disk"))
	makeFolder(t, filepath.Join(f.root, "one"))

	f.requireFound(t, false, single, films)

	writeFiles(t, f.root, "disk/left")
	f.requireFound(t, false, slices.Concat(films, single), nil)
}

// TestAnArchiveDeletesWhatWasMovedAndWhatIsMutable, and names no other file as
// waiting, however many are gone. A machine which has heard no mode sends the
// moved ones alone.
func TestAnArchiveDeletesWhatWasMovedAndWhatIsMutable(t *testing.T) {
	f := newFixture(t)
	f.lists(t, store.StatusMissing, numbered("gone", 30)...)
	f.lists(t, store.StatusMissing, "moved", "notes.xmp")
	row, err := f.GetByPath(t.Context(), f.peer.VolumeID, "moved")
	if err != nil {
		t.Fatal(err)
	}
	row.Path, row.Status = "moved here", store.StatusPresent
	if err := f.Upsert(t.Context(), row, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mode pathselect.Mode
		want []string
	}{
		{pathselect.Mode{Name: pathselect.ModeArchive}, []string{"moved"}},
		{pathselect.Mode{Name: pathselect.ModeArchive, MutableNames: []string{"*.xmp"}}, []string{"moved", "notes.xmp"}},
		{pathselect.Mode{}, []string{"moved"}},
	} {
		found, err := Find(t.Context(), f.Store, f.root, f.peer, c.mode, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := paths(found.Ready); !slices.Equal(got, c.want) || len(found.Waiting) > 0 {
			t.Errorf("%s: ready = %q and %d waiting, want %q and none", c.mode, got, len(found.Waiting), c.want)
		}
	}
}

// TestAMovedFolderDoesNotWait: its content is elsewhere in the volume.
func TestAMovedFolderDoesNotWait(t *testing.T) {
	f := newFixture(t)
	gone := numbered("from", 50)
	f.lists(t, store.StatusMissing, gone...)
	for i, rel := range numbered("to", 50) {
		row, err := f.GetByPath(t.Context(), f.peer.VolumeID, gone[i])
		if err != nil {
			t.Fatal(err)
		}
		row.Path, row.Status = rel, store.StatusPresent
		if err := f.Upsert(t.Context(), row, nil); err != nil {
			t.Fatal(err)
		}
	}
	makeFolder(t, filepath.Join(f.root, "from"))
	f.requireFound(t, false, gone, nil)
}
