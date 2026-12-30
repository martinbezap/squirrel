package sync

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	gosync "sync"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// setAside moves the copy at path out of the destination, as a wrong or older
// disk in its place would, and returns what puts it back with its mtime.
func (f *mirrorFixture) setAside(t *testing.T, path string) (putBack func()) {
	t.Helper()
	aside := filepath.Join(t.TempDir(), "aside")
	rename := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	rename(path, aside)
	return func() { rename(aside, path) }
}

func (f *mirrorFixture) wantLost(t *testing.T, want int) {
	t.Helper()
	if got := f.lostPaths(t); len(got) != want {
		t.Fatalf("lost = %v, want %d", got, want)
	}
}

// overwrite puts body at path and keeps the file's mtime.
func overwrite(t *testing.T, path, body string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyMirrorTakesBackACopyThatIsBack: a lost copy that is there again
// counts again from the next pass, which ends the alarm, and losing it once
// more raises the alarm once more.
func TestVerifyMirrorTakesBackACopyThatIsBack(t *testing.T) {
	f := offloadedMirror(t)
	putBack := f.setAside(t, f.dest("a.txt"))
	if rep := f.verify(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the alarm raised", rep)
	}
	putBack()

	rep := f.verify(t)

	if !rep.Clean() || rep.PathsBack != 1 || rep.Paths != 2 || !rep.AlarmCleared || rep.AlarmKept != "" {
		t.Fatalf("rep = %+v, want one copy back and the alarm cleared", rep)
	}
	f.wantLost(t, 0)
	f.requireVerified(t, "a.txt", true)
	if level := f.statusLevel(t); level != status.LevelOK {
		t.Errorf("status = %v, want green", level)
	}
	if again := f.verify(t); again.PathsBack != 0 || again.Paths != 2 {
		t.Errorf("next pass = %+v, want an ordinary pass over both copies", again)
	}

	f.loseOnlyCopy(t)
	if rep := f.verify(t); !rep.AlarmRaised || len(rep.PathsMissing) != 1 {
		t.Fatalf("rep = %+v, want the second loss to raise the alarm", rep)
	}
}

// TestVerifyMirrorTakesBackAnAcknowledgedCopy: `verify clear-alarm` ends the alarm of
// a loss without giving the copy up: once it is back it counts, and a new loss
// of it raises the alarm.
func TestVerifyMirrorTakesBackAnAcknowledgedCopy(t *testing.T) {
	f := offloadedMirror(t)
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	ackAlarm(t, f.store, "usb")
	putBack()

	if rep := f.verify(t); rep.PathsBack != 1 {
		t.Fatalf("rep = %+v, want the copy back", rep)
	}
	f.loseOnlyCopy(t)
	if rep := f.verify(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the alarm raised", rep)
	}
}

// TestVerifyMirrorTakesBackADisplacedCopy: an old version in history comes
// back as displaced.
func TestVerifyMirrorTakesBackADisplacedCopy(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.index(t)
	f.mustPush(t)
	f.write(t, "a.txt", "second")
	f.index(t)
	displacing := f.mustPush(t)
	old := f.onDisk(historyName("pics", displacing.RunID, "a.txt"))
	putBack := f.setAside(t, old)
	f.verify(t)
	putBack()

	if rep := f.verify(t); rep.PathsBack != 1 || !rep.AlarmCleared {
		t.Fatalf("rep = %+v, want the old version back and the alarm cleared", rep)
	}
	for _, r := range f.rows(t) {
		if r.DisplacedRunID.Valid && r.State != store.RemotePathDisplaced {
			t.Errorf("row = %+v, want it displaced", r)
		}
	}
}

// TestVerifyMirrorTakesOneCopyBackPerPlaceInHistory: two lost records of one
// place in history describe one file, which counts once.
func TestVerifyMirrorTakesOneCopyBackPerPlaceInHistory(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.index(t)
	f.mustPush(t)
	f.write(t, "a.txt", "second")
	f.index(t)
	displacing := f.mustPush(t)
	putBack := f.setAside(t, f.onDisk(historyName("pics", displacing.RunID, "a.txt")))
	f.verify(t)
	const columns = "destination, folder_id, name, content_id, written_run_id, state, displaced_run_id, mtime_ns"
	f.execIndex(t, "INSERT INTO remote_paths ("+columns+") SELECT "+columns+" FROM remote_paths WHERE state = 'lost'")
	putBack()

	if rep := f.verify(t); rep.PathsBack != 1 {
		t.Fatalf("rep = %+v, want one copy back", rep)
	}
}

// TestVerifyMirrorLeavesACopyThatIsNotBackLost: a lost copy that is gone,
// changed or unreadable stays lost, and that is no finding, fails no pass and
// raises no alarm.
func TestVerifyMirrorLeavesACopyThatIsNotBackLost(t *testing.T) {
	cases := map[string]func(t *testing.T, path string, putBack func()){
		"still gone": func(*testing.T, string, func()) {},
		"another size": func(t *testing.T, path string, putBack func()) {
			putBack()
			overwrite(t, path, "first, and longer")
		},
		"another time": func(t *testing.T, path string, putBack func()) {
			putBack()
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		},
		"other bytes behind the same size and time": func(t *testing.T, path string, putBack func()) {
			putBack()
			overwrite(t, path, "FIRST")
		},
		"a folder in its place": func(t *testing.T, path string, _ func()) {
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"unreadable": func(t *testing.T, path string, putBack func()) {
			putBack()
			unreadable(t, path)
		},
	}
	for name, leave := range cases {
		t.Run(name, func(t *testing.T) {
			f := offloadedMirror(t)
			putBack := f.setAside(t, f.dest("a.txt"))
			f.verify(t)
			ackAlarm(t, f.store, "usb")
			leave(t, f.dest("a.txt"), putBack)

			rep := f.verify(t)

			if !rep.Clean() || rep.PathsBack != 0 || rep.AlarmRaised || rep.Unchecked != 0 {
				t.Fatalf("rep = %+v, want a clean pass that takes nothing back", rep)
			}
			f.wantLost(t, 1)
			f.wantAlarm(t, false)
			f.requireVerified(t, "a.txt", false)
		})
	}
}

// TestVerifyMirrorTakesOneCopyBackPerPlace: the lost records of one path
// describe one place: the one whose content is there comes back, and of two
// with that content the newer one.
func TestVerifyMirrorTakesOneCopyBackPerPlace(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "one")
			f.index(t)
			f.mustPush(t)
			putBackOne := f.setAside(t, f.dest("a.txt"))
			f.verify(t)
			f.write(t, "a.txt", "three")
			f.index(t)
			f.mustPush(t)
			f.remove(t, f.dest("a.txt"))
			f.verify(t)
			f.mustPush(t)
			putBackThree := f.setAside(t, f.dest("a.txt"))
			f.verify(t)
			f.wantLost(t, 3)
			rows := f.rows(t)

			putBackOne()
			if rep := f.verify(t); rep.PathsBack != 1 {
				t.Fatalf("rep = %+v, want one copy back", rep)
			}
			f.wantLive(t, rows[0].ID)

			f.remove(t, f.dest("a.txt"))
			f.verify(t)
			putBackThree()
			if rep := f.verify(t); rep.PathsBack != 1 {
				t.Fatalf("rep = %+v, want one copy back", rep)
			}
			f.wantLive(t, rows[2].ID)
		})
	}
}

// wantLive checks that the row id is the volume's only live one.
func (f *mirrorFixture) wantLive(t *testing.T, id int64) {
	t.Helper()
	live, err := f.store.ListLiveRemotePaths(context.Background(), "usb", f.volumeID(t))
	if err != nil || len(live) != 1 || live[0].ID != id {
		t.Fatalf("live = %+v, %v; want row %d alone", live, err, id)
	}
}

// TestVerifyMirrorTakesNothingBackWhileASyncWorks: the copy stays lost while
// the volume's tree is held, without a finding, and the next pass takes it.
func TestVerifyMirrorTakesNothingBackWhileASyncWorks(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "first")
			f.index(t)
			f.mustPush(t)
			putBack := f.setAside(t, f.dest("a.txt"))
			f.verify(t)
			putBack()
			lock, err := f.store.LockSync("pics", "usb")
			if err != nil {
				t.Fatal(err)
			}

			if rep := f.verify(t); !rep.Clean() || rep.PathsBack != 0 {
				t.Fatalf("rep = %+v, want nothing taken back while the tree is held", rep)
			}
			f.wantLost(t, 1)

			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			if rep := f.verify(t); rep.PathsBack != 1 {
				t.Fatalf("rep = %+v, want the copy back", rep)
			}
		})
	}
}

// secondLook runs hook before the second Stat of name.
type secondLook struct {
	transport
	name  string
	looks *int
	hook  func()
}

func (s secondLook) Stat(ctx context.Context, name string) (entry, error) {
	if name == s.name {
		if *s.looks++; *s.looks == 2 {
			s.hook()
		}
	}
	return s.transport.Stat(ctx, name)
}

// TestVerifyMirrorLooksAgainUnderTheLock: a sync may move a copy away after the
// pass read it and be gone before the pass holds the tree.
func TestVerifyMirrorLooksAgainUnderTheLock(t *testing.T) {
	ctx := context.Background()
	f := offloadedMirror(t)
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	putBack()
	lost, err := f.store.ListLostRemotePaths(ctx, "usb")
	if err != nil || len(lost) != 1 {
		t.Fatalf("lost rows = %+v, %v; want one", lost, err)
	}
	tr, _, err := openReadOnly(ctx, f.pair.Destination)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	var held error
	hooked := secondLook{transport: tr, name: "pics/a.txt", looks: new(int), hook: func() {
		_, held = f.store.LockSync("pics", "usb")
		f.remove(t, f.dest("a.txt"))
	}}
	rep := RemoteVerifyReport{Destination: "usb"}
	pass := &mirrorPass{s: f.store, dest: f.pair.Destination, rep: &rep, lostIn: map[int64]bool{}, volumes: []string{"pics"}}

	if err := pass.takeBackCopies(ctx, hooked, lost); err != nil || rep.PathsBack != 0 {
		t.Fatalf("takeBackCopies = %v with %d back, want the copy left lost", err, rep.PathsBack)
	}
	if !errors.Is(held, store.ErrSyncLocked) {
		t.Fatalf("LockSync at the second look = %v, want the pass to hold the tree", held)
	}
}

// TestVerifyMirrorThatFindsNoCopyCountsAsNoCheck: finding none of the lost
// copies proves nothing, so such a pass counts as no check and the failure that
// found them stands while the alarm does. A pass that finds one back counts.
func TestVerifyMirrorThatFindsNoCopyCountsAsNoCheck(t *testing.T) {
	ctx := context.Background()
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alone")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "a.txt")
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	found, err := f.store.VerifyHistory(ctx)
	if err != nil || len(found.Standing) != 1 {
		t.Fatalf("standing failures = %+v, %v; want the loss", found.Standing, err)
	}

	passOverNothing := func(alarmKept bool) {
		t.Helper()
		rep := f.verify(t)
		if rep.PathsLost != 1 || (rep.AlarmKept != "") != alarmKept {
			t.Fatalf("rep = %+v, want one copy on record as lost, alarm kept = %t", rep, alarmKept)
		}
		look, err := f.store.GetRun(ctx, rep.RunID)
		if err != nil || look.Status != store.RunStatusSuccess || !look.EndedAtNs.Valid {
			t.Fatalf("run of the look = %+v, %v; want an ended one", look, err)
		}
		want := found.Standing
		if !alarmKept {
			want = nil
		}
		history, err := f.store.VerifyHistory(ctx)
		if err != nil || !maps.Equal(history.Standing, want) || !maps.Equal(history.Checked, found.Checked) {
			t.Fatalf("history = %+v, %v; want %+v to stand and no check", history, err, want)
		}
	}
	passOverNothing(true)
	ackAlarm(t, f.store, "usb")
	passOverNothing(false)
	f.mustPush(t)
	passOverNothing(false)

	putBack()
	rep := f.verify(t)
	run, err := f.store.GetRun(ctx, rep.RunID)
	if err != nil || run.Status != store.RunStatusSuccess || rep.PathsBack != 1 {
		t.Fatalf("rep = %+v, run = %+v, %v; want a successful pass with the copy back", rep, run, err)
	}
	history, err := f.store.VerifyHistory(ctx)
	if err != nil || len(history.Standing) != 0 {
		t.Fatalf("standing failures = %+v, %v; want none", history.Standing, err)
	}
}

// TestVerifyMirrorRenewsNoEvidenceWhileACopyStaysLost: a successful pass over
// lost copies alone leaves the volume's evidence demoted, and the pass that
// takes the copy back raises it again.
func TestVerifyMirrorRenewsNoEvidenceWhileACopyStaysLost(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alone")
	f.index(t)
	f.mustPush(t)
	wantMethod := func(method string) {
		t.Helper()
		if comps := volumeComponents(t, f.store, "pics", "usb"); len(comps) != 1 || comps[0].VerifyMethod != method {
			t.Fatalf("vector = %+v, want %s", comps, method)
		}
	}
	wantMethod(store.VerifyMethodFingerprint)

	putBack := f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	ackAlarm(t, f.store, "usb")
	f.verify(t)
	wantMethod(store.VerifyMethodPresenceSize)

	putBack()
	f.verify(t)
	wantMethod(store.VerifyMethodFingerprint)
}

// TestVerifyMirrorNeedsTheMarkerForLostCopies: a disk that isn't mounted
// fails the pass, also for a volume that has only lost copies.
func TestVerifyMirrorNeedsTheMarkerForLostCopies(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "alone")
			f.index(t)
			f.mustPush(t)
			putBack := f.setAside(t, f.dest("a.txt"))
			f.verify(t)
			putBack()
			f.remove(t, filepath.Join(f.dst, "pics", volmark.MarkerName))

			rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)

			if err == nil || rep.PathsBack != 0 || rep.AlarmCleared {
				t.Fatalf("VerifyRemote = %+v, %v; want the pass refused", rep, err)
			}
			f.wantLost(t, 1)
			f.wantAlarm(t, true)
		})
	}
}

// TestVerifyMirrorOverSFTPTakesBackByStat: over sftp a copy that is back
// counts again by its size and mtime, without a verification, so nothing that
// frees a file or holds a freed one counts it.
func TestVerifyMirrorOverSFTPTakesBackByStat(t *testing.T) {
	ctx := context.Background()
	f := setupMirrorFixtureOn(t, sftpBackend)
	f.write(t, "a.txt", "first")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "a.txt")
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	f.execIndex(t, `UPDATE remote_paths SET verified_at_ns = 1 WHERE state = 'lost'`)
	putBack()

	rep := f.verify(t)

	if !rep.Clean() || rep.PathsBack != 1 || rep.PathsReread != 0 || !rep.AlarmCleared {
		t.Fatalf("rep = %+v, want one copy back and the alarm cleared", rep)
	}
	f.wantLost(t, 0)
	rows, err := f.store.ListStoredRemotePaths(ctx, "usb")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Verified {
			t.Errorf("row %s is verified, want no verification over sftp", r.Path)
		}
	}
	f.requireVerified(t, "a.txt", false)
	row, err := f.store.GetByPath(ctx, f.volumeID(t), "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	proofs, err := f.store.ContentProofKeysOn(ctx, "usb", []int64{row.ContentID})
	if err != nil || len(proofs) != 0 {
		t.Errorf("proofs = %v, %v; want none", proofs, err)
	}
	if pending, err := f.store.CountVolumeContentsPendingFingerprint(ctx, f.volumeID(t), "usb"); err != nil || pending != 2 {
		t.Errorf("pending = %d, %v; want both contents still without a fingerprint", pending, err)
	}
}

// TestVerifyMirrorOverSFTPKeepsTheAlarmForTheOtherLoss: a copy that is back
// ends the alarm only when no other loss stands, and losing it again raises
// the alarm again, also after `verify clear-alarm`.
func TestVerifyMirrorOverSFTPKeepsTheAlarmForTheOtherLoss(t *testing.T) {
	f := setupMirrorFixtureOn(t, sftpBackend)
	f.write(t, "a.txt", "first")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "a.txt")
	f.offload(t, "b.txt")
	putBack := f.setAside(t, f.dest("a.txt"))
	f.remove(t, f.dest("b.txt"))
	f.verify(t)
	putBack()

	rep := f.verify(t)
	if rep.PathsBack != 1 || rep.AlarmCleared || rep.AlarmKept == "" {
		t.Fatalf("rep = %+v, want one copy back and the alarm kept for the other", rep)
	}
	ackAlarm(t, f.store, "usb")
	f.loseOnlyCopy(t)
	if rep := f.verify(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the second loss to raise the alarm", rep)
	}
}

// TestVerifyMirrorWithoutAStoredCopyNeedsOneMarker: one volume may have left the
// mirror, folder and all, and the pass still looks for the others' lost copies.
// No marker at all reads as a disk that is not mounted.
func TestVerifyMirrorWithoutAStoredCopyNeedsOneMarker(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "first")
			f.index(t)
			f.mustPush(t)
			docs := f.otherVolume(t, "docs")
			docs.write(t, "d.txt", "kept")
			if _, err := index.Index(context.Background(), f.store, docs.src, index.Options{Name: "docs"}); err != nil {
				t.Fatal(err)
			}
			docs.mustPush(t)
			f.setAside(t, f.dest("a.txt"))
			putBack := f.setAside(t, filepath.Join(f.dst, "docs", "d.txt"))
			f.verify(t)
			if err := os.RemoveAll(filepath.Join(f.dst, "pics")); err != nil {
				t.Fatal(err)
			}
			putBack()
			putMarker := f.setAside(t, filepath.Join(f.dst, "docs", volmark.MarkerName))

			rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
			if err == nil || rep.PathsBack != 0 || rep.AlarmCleared {
				t.Fatalf("VerifyRemote = %+v, %v; want the pass refused without any marker", rep, err)
			}

			putMarker()
			if rep := f.verify(t); rep.PathsBack != 1 || rep.RunID == 0 {
				t.Fatalf("rep = %+v, want the copy in docs back", rep)
			}
			f.wantLost(t, 1)
		})
	}
}

// TestVerifyMirrorEndsThePassWhenTheRootGoesAtALostCopy: a disk that goes away
// while the pass looks for a lost copy, or a cancel, fails the pass, as it does
// at any other copy.
func TestVerifyMirrorEndsThePassWhenTheRootGoesAtALostCopy(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(t *testing.T, volumeDir string){
		"the volume folder stops answering": func(t *testing.T, volumeDir string) {
			if err := os.Chmod(volumeDir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(volumeDir, 0o755) })
		},
		"cancelled": nil,
	}
	for name, unmount := range cases {
		t.Run(name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every folder")
			}
			f := offloadedMirror(t)
			putBack := f.setAside(t, f.dest("a.txt"))
			f.verify(t)
			putBack()
			lost, err := f.store.ListLostRemotePaths(ctx, "usb")
			if err != nil || len(lost) != 1 {
				t.Fatalf("lost rows = %+v, %v; want one", lost, err)
			}
			tr, _, err := openReadOnly(ctx, f.pair.Destination)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tr.Close() }()
			during, cancel := context.WithCancel(ctx)
			defer cancel()
			hooked := statHook{transport: tr, name: "pics/a.txt", once: &gosync.Once{}, hook: func() {
				if unmount == nil {
					cancel()
					return
				}
				unmount(t, filepath.Join(f.dst, "pics"))
			}}
			rep := RemoteVerifyReport{Destination: "usb"}
			pass := &mirrorPass{s: f.store, dest: f.pair.Destination, rep: &rep, lostIn: map[int64]bool{}, volumes: []string{"pics"}}

			err = pass.takeBackCopies(during, hooked, lost)

			if err == nil || rep.PathsBack != 0 {
				t.Fatalf("takeBackCopies = %v with %d back, want the pass ended", err, rep.PathsBack)
			}
		})
	}
}

// TestVerifyMirrorEndsThePassWhenTheRootIsGoneAtALostVolume: a root that went
// away after the pass began fails it, also when the next look is at the marker
// of a lost copy's volume.
func TestVerifyMirrorEndsThePassWhenTheRootIsGoneAtALostVolume(t *testing.T) {
	ctx := context.Background()
	f := offloadedMirror(t)
	f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	lost, err := f.store.ListLostRemotePaths(ctx, "usb")
	if err != nil {
		t.Fatal(err)
	}
	tr, _, err := openReadOnly(ctx, f.pair.Destination)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	if err := os.RemoveAll(f.dst); err != nil {
		t.Fatal(err)
	}
	rep := RemoteVerifyReport{Destination: "usb"}
	pass := &mirrorPass{s: f.store, dest: f.pair.Destination, rep: &rep, lostIn: map[int64]bool{}, volumes: []string{"pics"}}

	if err := pass.takeBackCopies(ctx, tr, lost); err == nil {
		t.Fatal("takeBackCopies succeeded without the root")
	}
}

// TestVerifyMirrorLeavesOutALostVolumeWithoutItsMarker: a volume that has only
// lost copies and lacks its marker keeps them lost and unread, and the pass
// still checks the other volumes.
func TestVerifyMirrorLeavesOutALostVolumeWithoutItsMarker(t *testing.T) {
	cases := map[string]struct {
		leave func(t *testing.T, volumeDir string)
		back  int
	}{
		"its marker is in place": {func(*testing.T, string) {}, 1},
		"its folder is gone": {func(t *testing.T, volumeDir string) {
			if err := os.RemoveAll(volumeDir); err != nil {
				t.Fatal(err)
			}
		}, 0},
		"its marker is gone": {func(t *testing.T, volumeDir string) {
			if err := os.Remove(filepath.Join(volumeDir, volmark.MarkerName)); err != nil {
				t.Fatal(err)
			}
		}, 0},
		"its marker names another volume": {func(t *testing.T, volumeDir string) {
			overwrite(t, filepath.Join(volumeDir, volmark.MarkerName), `{"volume":"music"}`)
		}, 0},
	}
	for name, c := range cases {
		for _, b := range mirrorBackends {
			t.Run(name+"/"+b.name, func(t *testing.T) {
				f := setupMirrorFixtureOn(t, b)
				f.write(t, "a.txt", "first")
				f.index(t)
				f.mustPush(t)
				docs := f.otherVolume(t, "docs")
				docs.write(t, "d.txt", "kept")
				if _, err := index.Index(context.Background(), f.store, docs.src, index.Options{Name: "docs"}); err != nil {
					t.Fatal(err)
				}
				docs.mustPush(t)
				putBack := f.setAside(t, f.dest("a.txt"))
				f.verify(t)
				ackAlarm(t, f.store, "usb")
				putBack()
				c.leave(t, filepath.Join(f.dst, "pics"))
				f.remove(t, filepath.Join(f.dst, "docs", "d.txt"))

				rep := f.verify(t)

				if rep.PathsBack != c.back || !slices.Equal(rep.PathsMissing, []string{"docs/d.txt"}) || !rep.AlarmRaised {
					t.Fatalf("rep = %+v, want %d back and the loss in docs reported", rep, c.back)
				}
				f.wantLost(t, 1-c.back)
			})
		}
	}
}

// reachOverSFTP points the destination's name at the same root over sftp.
func (f *mirrorFixture) reachOverSFTP(t *testing.T) {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	body := "[destinations.usb]\n" + sftpSettings(t, f.dst, nil) + "format = \"mirror\"\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f.pair.Destination = cfg.Destinations["usb"]
}

// TestVerifyMirrorOverSFTPLeavesAReadCopyLost: a copy once read back on a local
// disk stays lost over sftp, where size and mtime can't show the damage a read
// found.
func TestVerifyMirrorOverSFTPLeavesAReadCopyLost(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alone")
	wholeSeconds := time.Unix(1_700_000_000, 0) // the precision sftp reports
	if err := os.Chtimes(f.source("a.txt"), wholeSeconds, wholeSeconds); err != nil {
		t.Fatal(err)
	}
	f.index(t)
	f.mustPush(t)
	f.damageQuietly(t, "a.txt")
	if rep := f.verify(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the damage found", rep)
	}
	f.reachOverSFTP(t)

	rep := f.verify(t)

	if rep.PathsBack != 0 || rep.AlarmCleared || rep.AlarmKept == "" {
		t.Fatalf("rep = %+v, want nothing back and the alarm kept", rep)
	}
	f.wantLost(t, 1)
	f.wantAlarm(t, true)
}

// TestVerifyMirrorTakesNothingBackOnceItsLookWasEnded: the run of a look over a
// mirror that lost everything can be ended from outside, as of any other pass.
func TestVerifyMirrorTakesNothingBackOnceItsLookWasEnded(t *testing.T) {
	ctx := context.Background()
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alone")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "a.txt")
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	putBack()
	end := func() {
		runs, err := f.store.ListRuns(ctx, store.ListRunsOpts{Descending: true, Limit: 1})
		if err != nil || len(runs) != 1 || runs[0].Status != store.RunStatusRunning {
			t.Errorf("latest run at the read = %+v, %v; want the running look", runs, err)
			return
		}
		if err := f.store.FinishRun(ctx, runs[0].ID, store.RunStatusFailed, "ended from outside", 0); err != nil {
			t.Error(err)
		}
	}

	rep, err := VerifyRemote(&atFirstMirrorRead{Context: ctx, during: end}, f.store, f.pair.Destination)

	if err == nil || rep.PathsBack != 0 {
		t.Errorf("verify = %+v, %v; want nothing taken back by an ended run", rep, err)
	}
	f.wantLost(t, 1)
}

// atFirstMirrorRead runs during once, when the pass that carries it starts to
// read a copy back.
type atFirstMirrorRead struct {
	context.Context
	once   gosync.Once
	during func()
}

func (c *atFirstMirrorRead) Err() error {
	if calledFrom(".lookForCopy") && calledFrom(".ctxReader.Read") {
		c.once.Do(c.during)
	}
	return c.Context.Err()
}
