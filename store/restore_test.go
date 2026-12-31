package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestIndexRestoresCountOnPastTheClock: the run of an index restore gets at least the
// current time in seconds, so a second restore from the same old copy gets a
// higher number than the first, and later runs count on from there: no number of
// a lost run comes round again.
func TestIndexRestoresCountOnPastTheClock(t *testing.T) {
	ctx := context.Background()
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	s, err := Open(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	install := func() int64 {
		t.Helper()
		id, err := PrepareSnapshotInstall(ctx, snapshot, filepath.Join(t.TempDir(), "installed.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	start := time.Now().Unix()
	first := install()
	if later := firstRunAfterInstall(t, snapshot); later <= start {
		t.Errorf("the first run after an install at %d = %d", start, later)
	}
	time.Sleep(1100 * time.Millisecond)
	second := install()

	if first < start || second <= first {
		t.Errorf("index restores started at %d got runs %d and %d", start, first, second)
	}
}

// firstRunAfterInstall installs the snapshot and begins one run in the copy.
func firstRunAfterInstall(t *testing.T, snapshot string) int64 {
	t.Helper()
	ctx := context.Background()
	installed := filepath.Join(t.TempDir(), "installed.db")
	if _, err := PrepareSnapshotInstall(ctx, snapshot, installed, ""); err != nil {
		t.Fatal(err)
	}
	s, err := Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	vol, err := s.CreateVolume(ctx, "pics", "/pics")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.BeginRun(ctx, RunKindSync, vol.ID, "hub")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRestoreRunOfAFolderNewHereCountsOnPastTheClock(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	vol, err := s.CreateVolume(ctx, "pics", "/pics")
	if err != nil {
		t.Fatal(err)
	}
	begin := func(newHere bool) int64 {
		t.Helper()
		id, err := s.BeginRestoreRun(ctx, vol.ID, "hub", newHere)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	if id := begin(false); id != 1 {
		t.Errorf("restore of a known folder = run %d, want 1", id)
	}
	start := time.Now().Unix()
	high := begin(true)
	if high < start {
		t.Errorf("restore of a new folder at %d = run %d", start, high)
	}
	if id := begin(true); id <= high {
		t.Errorf("the next one = run %d, after %d", id, high)
	}
}

// TestNewHere: only a successful push of this machine's own, or a freed file,
// makes a folder one the index knows.
func TestNewHere(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	vol, err := s.CreateVolume(ctx, "pics", "/pics")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := s.CreateNode(ctx, "hub", "https://hub.example")
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string, want bool) {
		t.Helper()
		got, err := s.NewHere(ctx, vol.ID)
		if err != nil || got != want {
			t.Errorf("%s: NewHere = %v, %v; want %v", what, got, err, want)
		}
	}
	finish := func(id int64, status string) {
		t.Helper()
		if err := s.FinishRun(ctx, id, status, "", 0); err != nil {
			t.Fatal(err)
		}
	}

	check("an empty index", true)
	received, err := s.BeginPeerSyncRun(ctx, vol.ID, peer.ID, 1, "hub")
	if err != nil {
		t.Fatal(err)
	}
	finish(received, RunStatusSuccess)
	check("after a sync from the peer", true)
	failed, err := s.BeginRefusedSyncRun(ctx, SyncRunSpec{VolumeID: vol.ID, Destination: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	finish(failed, RunStatusFailed)
	check("after a failed push", true)
	pushed, err := s.BeginRefusedSyncRun(ctx, SyncRunSpec{VolumeID: vol.ID, Destination: "disk"})
	if err != nil {
		t.Fatal(err)
	}
	finish(pushed, RunStatusSuccess)
	check("after a push", false)
}

// TestWrittenOver pins which ways out of a path count as other content written
// over the version there. The third run writes over it.
func TestWrittenOver(t *testing.T) {
	const name, beside = "trip/cat.jpg", "trip/cat (edited on nas, 31 December).jpg"
	const byPhone = "trip/cat (edited on phone, 31 December).jpg"
	cases := map[string]struct {
		// before, during and after are where else the content of name gets listed:
		// ahead of the run which writes over it, in that run, and in a later one.
		before, during, after string
		want                  bool
	}{
		"nowhere else":                {want: true},
		"an equal file":               {before: "trip/copy.jpg", want: true},
		"an equal file made later":    {after: "trip/later.jpg", want: true},
		"the history of another run":  {after: ".squirrel-history/run-2/trip/cat.jpg", want: true},
		"a new name of the same run":  {during: "trip/kitten.jpg"},
		"a former name, listed again": {before: "old.jpg", during: "old.jpg"},
		"the history of the run":      {after: ".squirrel-history/run-3/trip/cat.jpg"},
		"its second history folder":   {after: ".squirrel-history/run-3-2/trip/cat.jpg"},
		"kept beside the name":        {after: beside},
		"beside, by another machine":  {after: byPhone, want: true},
	}
	for how, c := range cases {
		t.Run(how, func(t *testing.T) {
			s, err := OpenWithOptions(filepath.Join(t.TempDir(), "test.db"), OpenOptions{NodeName: "nas"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			vol := makeVolume(t, s, "/v")
			run := func(files map[string]byte) {
				t.Helper()
				id, err := s.BeginRestoreRun(t.Context(), vol, "nas", false)
				if err != nil {
					t.Fatal(err)
				}
				for path, fill := range files {
					if path == "" {
						continue
					}
					row := FileRow{VolumeID: vol, Path: path, Blake3: digest(fill), SizeBytes: 1, Status: StatusPresent, FirstSeenRunID: id, LastSeenRunID: id}
					if err := s.RecordArrival(t.Context(), row, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.FinishRun(t.Context(), id, RunStatusSuccess, "", 0); err != nil {
					t.Fatal(err)
				}
			}
			run(map[string]byte{name: 1, c.before: 1})
			run(map[string]byte{c.before: 2})
			run(map[string]byte{name: 3, c.during: 1})
			run(map[string]byte{c.after: 1})

			over, err := s.WrittenOver(t.Context(), vol, name, digest(1))

			if err != nil || over != c.want {
				t.Errorf("written over = %v, %v, want %v", over, err, c.want)
			}
		})
	}
}
