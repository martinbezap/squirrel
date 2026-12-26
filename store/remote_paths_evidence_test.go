package store

import (
	"context"
	"database/sql"
	"testing"
)

// lostRows are the ids ListLostRemotePaths returns for "usb".
func lostRows(t *testing.T, s *Store) []int64 {
	t.Helper()
	rows, err := s.ListLostRemotePaths(context.Background(), "usb")
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func takeBack(t *testing.T, s *Store, id int64, checksum string, sinceNs int64) bool {
	t.Helper()
	taken, err := s.TakeBackRemotePath(context.Background(), id, checksum, sinceNs)
	if err != nil {
		t.Fatal(err)
	}
	return taken
}

func displacedRemotePath(t *testing.T, s *Store, d PathDelta, writtenRun, displacedRun int64) int64 {
	t.Helper()
	ctx := context.Background()
	id := liveRemotePath(t, s, d, writtenRun, "")
	if err := s.BeginRemotePathsDisplace(ctx, displacedRun, id); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmRemotePathsDisplaced(ctx, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestTakeBackRemotePath: a lost row returns to the state its place says, with
// a verification only for a copy that was read, and only a lost row moves.
func TestTakeBackRemotePath(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		displaced bool
		checksum  string
		want      string
	}{
		"live, read":          {false, "abc", RemotePathLive},
		"live, not read":      {false, "", RemotePathLive},
		"displaced, read":     {true, "abc", RemotePathDisplaced},
		"displaced, not read": {true, "", RemotePathDisplaced},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t)
			d, vID, runID := remotePathFixture(t, s)
			var id int64
			if c.displaced {
				id = displacedRemotePath(t, s, d, runID, runID)
			} else {
				id = liveRemotePath(t, s, d, runID, "")
			}
			if takeBack(t, s, id, c.checksum, NowNs()) {
				t.Fatal("a row that isn't lost was taken back")
			}
			loseRow(t, s, id, c.want, runID)
			if _, err := s.db.ExecContext(ctx, `UPDATE remote_paths SET verified_at_ns = 1`); err != nil {
				t.Fatal(err)
			}

			if !takeBack(t, s, id, c.checksum, NowNs()) {
				t.Fatal("want the row taken back")
			}

			rows, err := s.ListRemotePaths(ctx, "usb", vID)
			if err != nil || len(rows) != 1 || rows[0].State != c.want || rows[0].Checksum.String != c.checksum {
				t.Fatalf("rows = %+v, %v; want %s with checksum %q", rows, err, c.want, c.checksum)
			}
			var verified sql.NullInt64
			if err := s.db.QueryRowContext(ctx, `SELECT verified_at_ns FROM remote_paths`).Scan(&verified); err != nil {
				t.Fatal(err)
			}
			if verified.Valid != (c.checksum != "") || verified.Int64 == 1 {
				t.Errorf("verified_at_ns = %v, want a fresh stamp for a read copy and none otherwise", verified)
			}
		})
	}
}

// TestTakeBackRemotePathNeedsAReadForAFingerprint: a row that records a
// fingerprint comes back only after a read, which alone can show damage behind
// an unchanged size and mtime.
func TestTakeBackRemotePathNeedsAReadForAFingerprint(t *testing.T) {
	s := openTestStore(t)
	d, _, run := remotePathFixture(t, s)
	id := liveRemotePath(t, s, d, run, "abc")
	loseRow(t, s, id, RemotePathLive, run)

	if takeBack(t, s, id, "", NowNs()) {
		t.Fatal("taken back without a read")
	}
	if !takeBack(t, s, id, "abc", NowNs()) {
		t.Fatal("want the row taken back after a read")
	}
}

// TestLostRemotePathWaitsForAFreePlace: a lost row is neither listed nor taken
// back while another row is, or may be, where it was.
func TestLostRemotePathWaitsForAFreePlace(t *testing.T) {
	ctx := context.Background()
	type fixture struct {
		s                        *Store
		d                        PathDelta
		run, historyRun, another int64
	}
	liveSpot := func(t *testing.T, f fixture) int64 {
		id := liveRemotePath(t, f.s, f.d, f.run, "")
		loseRow(t, f.s, id, RemotePathLive, f.run)
		return id
	}
	historySpot := func(t *testing.T, f fixture) int64 {
		id := displacedRemotePath(t, f.s, f.d, f.run, f.historyRun)
		loseRow(t, f.s, id, RemotePathDisplaced, f.run)
		return id
	}
	displacing := func(t *testing.T, f fixture, run int64) {
		id := liveRemotePath(t, f.s, f.d, f.run, "")
		if err := f.s.BeginRemotePathsDisplace(ctx, run, id); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]struct {
		lose  func(t *testing.T, f fixture) int64
		other func(t *testing.T, f fixture)
		free  bool
	}{
		"live at the path": {liveSpot, func(t *testing.T, f fixture) {
			liveRemotePath(t, f.s, f.d, f.run, "")
		}, false},
		"committing at the path": {liveSpot, func(t *testing.T, f fixture) {
			if _, err := f.s.BeginRemotePathCommit(ctx, commitWrite(f.d, f.run)); err != nil {
				t.Fatal(err)
			}
		}, false},
		"leaving the path": {liveSpot, func(t *testing.T, f fixture) { displacing(t, f, f.historyRun) }, false},
		"moved into history": {liveSpot, func(t *testing.T, f fixture) {
			displacedRemotePath(t, f.s, f.d, f.run, f.historyRun)
		}, true},
		"history, a live version at the path": {historySpot, func(t *testing.T, f fixture) {
			liveRemotePath(t, f.s, f.d, f.run, "")
		}, true},
		"history, one on its way there": {historySpot, func(t *testing.T, f fixture) {
			displacing(t, f, f.historyRun)
		}, false},
		"history, one there": {historySpot, func(t *testing.T, f fixture) {
			displacedRemotePath(t, f.s, f.d, f.run, f.historyRun)
		}, false},
		"history of another run": {historySpot, func(t *testing.T, f fixture) {
			displacedRemotePath(t, f.s, f.d, f.run, f.another)
		}, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t)
			d, vID, run := remotePathFixture(t, s)
			f := fixture{s: s, d: d, run: run, historyRun: makeRun(t, s, vID), another: makeRun(t, s, vID)}
			id := c.lose(t, f)
			c.other(t, f)

			if listed := len(lostRows(t, s)) == 1; listed != c.free {
				t.Errorf("listed = %t, want %t", listed, c.free)
			}
			if taken := takeBack(t, s, id, "", NowNs()); taken != c.free {
				t.Errorf("taken back = %t, want %t", taken, c.free)
			}
		})
	}
}

// TestListLostRemotePathsNewestFirst: of two lost rows describing one place the
// newer one is offered first, and only one of them comes back.
func TestListLostRemotePathsNewestFirst(t *testing.T) {
	s := openTestStore(t)
	d, _, run := remotePathFixture(t, s)
	older := liveRemotePath(t, s, d, run, "")
	loseRow(t, s, older, RemotePathLive, run)
	newer := liveRemotePath(t, s, d, run, "")
	loseRow(t, s, newer, RemotePathLive, run)

	if got := lostRows(t, s); len(got) != 2 || got[0] != newer || got[1] != older {
		t.Fatalf("lost rows = %v, want %d then %d", got, newer, older)
	}
	if !takeBack(t, s, newer, "", NowNs()) || takeBack(t, s, older, "", NowNs()) {
		t.Fatal("want the newer row alone taken back")
	}
}

// TestTakeBackRemotePathWaitsForSyncs: a sync of the row's volume to the
// destination planned from the row as lost, so the row stays lost while one
// runs, and after one ran since the copy was looked at.
func TestTakeBackRemotePathWaitsForSyncs(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	d, vID, run := remotePathFixture(t, s)
	id := liveRemotePath(t, s, d, run, "")
	loseRow(t, s, id, RemotePathLive, run)
	begin := func(volumeID int64, destination string) int64 {
		t.Helper()
		sync, err := s.BeginRefusedSyncRun(ctx, SyncRunSpec{VolumeID: volumeID, Destination: destination})
		if err != nil {
			t.Fatal(err)
		}
		return sync
	}
	finish := func(sync int64) {
		t.Helper()
		if err := s.FinishRun(ctx, sync, RunStatusSuccess, "", 0); err != nil {
			t.Fatal(err)
		}
	}

	running := begin(vID, "usb")
	if takeBack(t, s, id, "", NowNs()) {
		t.Fatal("taken back while a sync runs")
	}
	before := NowNs()
	finish(running)
	if takeBack(t, s, id, "", before) {
		t.Fatal("taken back although a sync ran since the copy was looked at")
	}

	begin(vID, "other")
	begin(makeVolume(t, s, "/w"), "usb")
	if !takeBack(t, s, id, "", NowNs()) {
		t.Fatal("want syncs elsewhere, and ended ones, left out")
	}
}
