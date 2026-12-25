package sync

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	gosync "sync"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

func (f *mirrorFixture) wantAlarm(t *testing.T, want bool) {
	t.Helper()
	_, err := f.store.GetDestinationAlarm(context.Background(), "usb")
	if got := err == nil; got != want || (err != nil && !store.IsNotFound(err)) {
		t.Fatalf("alarm standing = %t (%v), want %t", got, err, want)
	}
}

func (f *mirrorFixture) statusLevel(t *testing.T) status.Level {
	t.Helper()
	report, err := status.Build(context.Background(), f.store, &config.Config{
		Volumes:      map[string]*config.Volume{"pics": f.pair.Volume},
		Destinations: map[string]*config.Destination{"usb": f.pair.Destination},
	})
	if err != nil || len(report.Volumes) != 1 {
		t.Fatalf("status = %+v, %v; want one volume", report.Volumes, err)
	}
	return report.Volumes[0].Level()
}

func (f *mirrorFixture) remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func (f *mirrorFixture) source(rel string) string {
	return filepath.Join(f.src, filepath.FromSlash(rel))
}

// failedPush runs one push that must not succeed.
func (f *mirrorFixture) failedPush(t *testing.T) {
	t.Helper()
	if rep, err := f.push(t, Options{}); err == nil {
		t.Fatalf("push = %+v, want it failed", rep)
	}
}

// TestSyncRaisesTheAlarmForALostLastCopy: a sync that finds the only copy of
// an offloaded file gone latches the alarm, which a clean verify pass keeps
// and `verify ack` ends.
func TestSyncRaisesTheAlarmForALostLastCopy(t *testing.T) {
	f := offloadedMirror(t)
	f.loseOnlyCopy(t)
	f.write(t, "a.txt", "different")
	f.index(t)

	rep := f.mustPush(t)

	f.wantAlarm(t, true)
	if !warned(rep, "now in alarm") || !warned(rep, "`squirrel verify ack usb`") || warned(rep, "writes it again") {
		t.Errorf("warnings = %q, want the alarm and the way out, and no word of writing the copy again", rep.Warnings)
	}
	if level := f.statusLevel(t); level != status.LevelCritical {
		t.Errorf("status = %v, want red", level)
	}
	found := f.verify(t)
	if !found.Clean() || found.AlarmCleared || found.AlarmKept == "" {
		t.Errorf("verify = %+v, want a clean pass that keeps the alarm", found)
	}
	f.wantAlarm(t, true)

	if _, err := f.store.ClearDestinationAlarm(context.Background(), "usb", found.RunID, "tester"); err != nil {
		t.Fatalf("verify ack: %v", err)
	}
	f.mustPush(t)
	f.verify(t)
	f.wantAlarm(t, false)
}

// TestSyncedLossAlarmClearsOnceTheContentIsBack: the alarm a sync raised ends
// with a clean verify pass once a sync has written the content again.
func TestSyncedLossAlarmClearsOnceTheContentIsBack(t *testing.T) {
	f := offloadedMirror(t)
	f.loseOnlyCopy(t)
	f.write(t, "a.txt", "different")
	f.index(t)
	f.mustPush(t)
	f.wantAlarm(t, true)

	f.write(t, "found-again.txt", "first")
	f.index(t)
	f.mustPush(t)

	if rep := f.verify(t); !rep.AlarmCleared || rep.AlarmKept != "" {
		t.Errorf("verify = %+v, want the alarm cleared", rep)
	}
}

// halfSyncedMirror is a mirror whose only push failed on c.txt: a.txt and
// b.txt are recorded there, and the next push plans them again.
func halfSyncedMirror(t *testing.T) *mirrorFixture {
	t.Helper()
	f := setupMirrorFixture(t)
	f.oneAtATime()
	f.write(t, "a.txt", "first")
	f.write(t, "sub/b.txt", "beta")
	f.write(t, "c.txt", "gamma")
	f.index(t)
	unreadable(t, f.source("c.txt"))
	f.failedPush(t)
	if err := os.Chmod(f.source("c.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestSyncIntoAnEmptiedMirrorFolderRaisesNoAlarm: every file is still on
// this machine, so the sync writes each again without an alarm.
func TestSyncIntoAnEmptiedMirrorFolderRaisesNoAlarm(t *testing.T) {
	f := halfSyncedMirror(t)
	f.remove(t, f.dest("a.txt"))
	if err := os.RemoveAll(f.dest("sub")); err != nil {
		t.Fatal(err)
	}

	f.mustPush(t)

	f.wantAlarm(t, false)
	if f.readDest(t, "a.txt") != "first" || f.readDest(t, "sub/b.txt") != "beta" {
		t.Error("the emptied folder was not written again")
	}
	if got := f.lostPaths(t); len(got) != 2 {
		t.Errorf("lost = %v, want a.txt and sub/b.txt", got)
	}
	if rep := f.verify(t); !rep.Clean() || rep.AlarmRaised {
		t.Errorf("verify = %+v, want a clean pass without an alarm", rep)
	}
}

// TestSyncAlarmsForAMovedContentOnlyWhereNoPushSendsIt: a lost copy whose
// content is at another path is quiet, since the push writes it there, unless
// that path is one a push leaves out.
func TestSyncAlarmsForAMovedContentOnlyWhereNoPushSendsIt(t *testing.T) {
	cases := map[string]struct {
		movedTo   string
		wantAlarm bool
	}{
		"a path the push writes":   {movedTo: "moved.txt"},
		"a path a push leaves out": {movedTo: RestoreHistoryDirName + "/a.txt", wantAlarm: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := setupMirrorFixture(t)
			f.write(t, "a.txt", "first")
			f.index(t)
			f.mustPush(t)
			f.write(t, c.movedTo, "first")
			f.write(t, "a.txt", "different")
			f.index(t)
			f.remove(t, f.dest("a.txt"))

			f.mustPush(t)

			f.wantAlarm(t, c.wantAlarm)
			if got := f.lostPaths(t); len(got) != 1 {
				t.Errorf("lost = %v, want a.txt", got)
			}
		})
	}
}

// TestSyncRaisesTheAlarmAcrossFileDirectorySwaps: a lost or changed copy of
// an offloaded file latches the alarm when a swap makes the sync look at it.
func TestSyncRaisesTheAlarmAcrossFileDirectorySwaps(t *testing.T) {
	cases := map[string]struct {
		offloaded string
		lose      func(t *testing.T, f *mirrorFixture)
		swap      func(t *testing.T, f *mirrorFixture)
	}{
		"a changed file replaced by a directory": {
			offloaded: "a",
			lose: func(t *testing.T, f *mirrorFixture) {
				if err := os.WriteFile(f.dest("a"), []byte("something else"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			swap: func(t *testing.T, f *mirrorFixture) { f.write(t, "a/inside", "new") },
		},
		"a directory without the file replaced by a file": {
			offloaded: "d/offloaded",
			lose:      func(t *testing.T, f *mirrorFixture) { f.remove(t, f.dest("d/offloaded")) },
			swap: func(t *testing.T, f *mirrorFixture) {
				f.remove(t, f.source("d"))
				f.write(t, "d", "new")
			},
		},
		"a gone directory replaced by a file": {
			offloaded: "d/offloaded",
			lose: func(t *testing.T, f *mirrorFixture) {
				if err := os.RemoveAll(f.dest("d")); err != nil {
					t.Fatal(err)
				}
			},
			swap: func(t *testing.T, f *mirrorFixture) {
				f.remove(t, f.source("d"))
				f.write(t, "d", "new")
			},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := setupMirrorFixture(t)
			f.write(t, c.offloaded, "only copy")
			f.index(t)
			f.mustPush(t)
			f.offload(t, c.offloaded)
			c.lose(t, f)
			c.swap(t, f)
			f.index(t)

			f.mustPush(t)

			f.wantAlarm(t, true)
		})
	}
}

// TestReconcileRaisesTheAlarmForADisplacementThatLostItsCopy: a displacing
// row whose version is neither at its path nor in history is a loss.
func TestReconcileRaisesTheAlarmForADisplacementThatLostItsCopy(t *testing.T) {
	cases := map[string]struct {
		twin      bool
		wantAlarm bool
	}{
		"the content is nowhere here":    {wantAlarm: true},
		"the content is at another path": {twin: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := setupMirrorFixture(t)
			f.write(t, "a.txt", "first")
			if c.twin {
				f.write(t, "twin.txt", "first")
			}
			f.index(t)
			f.mustPush(t)
			f.write(t, "a.txt", "second")
			f.index(t)
			if _, err := f.pushCrashing(t, func(call transportCall) bool {
				return call.op == "rename" && call.name == "pics/a.txt"
			}, crashBefore); err == nil {
				t.Fatal("push survived the crash")
			}
			f.remove(t, f.dest("a.txt"))

			rep := f.mustPush(t)

			f.wantAlarm(t, c.wantAlarm)
			if warned(rep, "now in alarm") != c.wantAlarm {
				t.Errorf("warnings = %q", rep.Warnings)
			}
		})
	}
}

// TestAVersionThatNeverLandedRaisesNoAlarm: a commit that never happened
// leaves no record, so neither the edit that follows nor a later verify pass
// counts it as a lost copy.
func TestAVersionThatNeverLandedRaisesNoAlarm(t *testing.T) {
	f := setupMirrorFixture(t)
	f.oneAtATime()
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	f.write(t, "b.txt", "never landed")
	f.index(t)
	if _, err := f.pushCrashing(t, func(call transportCall) bool {
		return call.op == "rename" && call.to == "pics/b.txt"
	}, crashBefore); err == nil {
		t.Fatal("push survived the crash")
	}
	f.write(t, "b.txt", "edited")
	f.failedPush(t)
	f.index(t)
	f.mustPush(t)

	f.wantAlarm(t, false)
	if got := f.rowsAt(t, "b.txt"); !slices.Equal(got, []string{store.RemotePathLive}) {
		t.Fatalf("b.txt rows = %v, want the edited version's alone", got)
	}
	f.remove(t, f.dest("a.txt"))
	f.verify(t)
	f.wantAlarm(t, true)
	f.write(t, "a-again.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	if rep := f.verify(t); !rep.AlarmCleared {
		t.Errorf("verify = %+v, want the alarm cleared", rep)
	}
}

// TestAWithdrawnCommitLeavesTheEvidenceAtFingerprint: a version that never
// reached its path holds no content back from fingerprint-verified evidence.
func TestAWithdrawnCommitLeavesTheEvidenceAtFingerprint(t *testing.T) {
	f := setupMirrorFixture(t)
	f.oneAtATime()
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	f.write(t, "b.txt", "never landed")
	f.index(t)
	if _, err := f.pushCrashing(t, func(call transportCall) bool {
		return call.op == "rename" && call.to == "pics/b.txt"
	}, crashBefore); err == nil {
		t.Fatal("push survived the crash")
	}
	f.remove(t, f.source("b.txt"))
	f.index(t)

	f.mustPush(t)

	vector, err := f.store.ListDestinationRunIDs(context.Background(), f.volumeID(t), "usb")
	if err != nil || len(vector) == 0 {
		t.Fatalf("vector = %+v, %v", vector, err)
	}
	for _, v := range vector {
		if v.VerifyMethod != store.VerifyMethodFingerprint {
			t.Errorf("evidence = %q, want %q", v.VerifyMethod, store.VerifyMethodFingerprint)
		}
	}
}

// TestALossThatASyncCouldNotRepairRaisesTheAlarmOnceTheFileIsGone: a sync
// finds a copy gone and fails before it writes it again. While the file is on
// this machine there is no alarm; once an index records it gone or changed, the
// next sync latches it.
func TestALossThatASyncCouldNotRepairRaisesTheAlarmOnceTheFileIsGone(t *testing.T) {
	commitFails := func(t *testing.T, f *mirrorFixture) {
		if _, err := f.pushCrashing(t, func(call transportCall) bool {
			return call.op == "rename" && call.to == "pics/a.txt"
		}, crashBefore); err == nil {
			t.Fatal("push survived the crash")
		}
	}
	cases := map[string]func(t *testing.T, f *mirrorFixture){
		"the file was deleted before the sync": func(t *testing.T, f *mirrorFixture) {
			f.remove(t, f.source("a.txt"))
			f.failedPush(t)
		},
		"the file was changed before the sync": func(t *testing.T, f *mirrorFixture) {
			f.write(t, "a.txt", "changed since the index")
			f.failedPush(t)
		},
		"the destination failed, then the file was deleted before the retry": func(t *testing.T, f *mirrorFixture) {
			commitFails(t, f)
			f.remove(t, f.source("a.txt"))
			f.failedPush(t)
		},
		"the destination failed, then the file was deleted and indexed": func(t *testing.T, f *mirrorFixture) {
			commitFails(t, f)
			f.remove(t, f.source("a.txt"))
		},
	}
	for name, lose := range cases {
		t.Run(name, func(t *testing.T) {
			f := halfSyncedMirror(t)
			f.remove(t, f.dest("a.txt"))
			lose(t, f)
			f.index(t)

			rep := f.mustPush(t)

			f.wantAlarm(t, true)
			if !warned(rep, "now in alarm") || !warned(rep, "pics/a.txt") {
				t.Errorf("warnings = %q, want the alarm and the lost copy", rep.Warnings)
			}
			if level := f.statusLevel(t); level != status.LevelCritical {
				t.Errorf("status = %v, want red", level)
			}
			if rep := f.verify(t); rep.AlarmCleared || rep.AlarmKept == "" {
				t.Errorf("verify = %+v, want the alarm kept", rep)
			}
		})
	}
}

// TestALossThatASyncRepairsLaterRaisesNoAlarm: a failure of the destination,
// or a file unreadable for a moment, leaves the file here, so the next sync
// writes its copy again.
func TestALossThatASyncRepairsLaterRaisesNoAlarm(t *testing.T) {
	cases := map[string]func(t *testing.T, f *mirrorFixture){
		"the destination failed": func(t *testing.T, f *mirrorFixture) {
			if _, err := f.pushCrashing(t, func(call transportCall) bool {
				return call.op == "rename" && call.to == "pics/a.txt"
			}, crashBefore); err == nil {
				t.Fatal("push survived the crash")
			}
		},
		"the file was unreadable": func(t *testing.T, f *mirrorFixture) {
			unreadable(t, f.source("a.txt"))
			f.failedPush(t)
			if err := os.Chmod(f.source("a.txt"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			f := halfSyncedMirror(t)
			f.remove(t, f.dest("a.txt"))
			fail(t, f)
			f.wantAlarm(t, false)
			f.index(t)

			f.mustPush(t)

			f.wantAlarm(t, false)
			if got := f.readDest(t, "a.txt"); got != "first" {
				t.Errorf("a.txt = %q, want it written again", got)
			}
		})
	}
}

// ackAlarm is `squirrel verify ack <destination>`.
func ackAlarm(t *testing.T, s *store.Store, destination string) {
	t.Helper()
	ctx := context.Background()
	alarm, err := s.GetDestinationAlarm(ctx, destination)
	if err != nil {
		t.Fatalf("no alarm to acknowledge: %v", err)
	}
	if _, err := s.ClearDestinationAlarm(ctx, destination, alarm.RaisedRunID, "tester"); err != nil {
		t.Fatal(err)
	}
}

// TestAnAcknowledgedLossStaysAcknowledged: once `verify ack` covered a lost
// copy, no later sync raises it again.
func TestAnAcknowledgedLossStaysAcknowledged(t *testing.T) {
	cases := map[string]func(t *testing.T, f *mirrorFixture){
		"syncs that succeed": func(t *testing.T, f *mirrorFixture) {
			f.mustPush(t)
			f.mustPush(t)
		},
		"syncs that keep failing": func(t *testing.T, f *mirrorFixture) {
			f.write(t, "c.txt", "gamma")
			f.index(t)
			unreadable(t, f.source("c.txt"))
			f.failedPush(t)
			f.wantAlarm(t, false)
			f.failedPush(t)
		},
		"another file at the offloaded path": func(t *testing.T, f *mirrorFixture) {
			f.write(t, "a.txt", "different")
			f.index(t)
			f.mustPush(t)
		},
	}
	for name, sync := range cases {
		t.Run(name, func(t *testing.T) {
			f := offloadedMirror(t)
			f.loseOnlyCopy(t)
			f.verify(t)
			ackAlarm(t, f.store, "usb")

			sync(t, f)

			f.wantAlarm(t, false)
		})
	}
}

// TestAQuietLossAfterAnAcknowledgementStillAlarms: an acknowledgement covers
// what the volume had stopped holding by then. A file that leaves it later
// raises the alarm, also while no sync has succeeded since.
func TestAQuietLossAfterAnAcknowledgementStillAlarms(t *testing.T) {
	f := halfSyncedMirror(t)
	f.remove(t, f.dest("sub/b.txt"))
	f.verify(t)
	ackAlarm(t, f.store, "usb")
	f.remove(t, f.dest("a.txt"))
	if _, err := f.pushCrashing(t, func(call transportCall) bool {
		return call.op == "rename" && call.to == "pics/a.txt"
	}, crashBefore); err == nil {
		t.Fatal("push survived the crash")
	}
	f.wantAlarm(t, false)
	f.remove(t, f.source("a.txt"))
	f.index(t)

	rep := f.mustPush(t)

	f.wantAlarm(t, true)
	if !warned(rep, "pics/a.txt") {
		t.Errorf("warnings = %q, want the lost copy named", rep.Warnings)
	}
}

// TestAFileThatLeftWhileTheAckRanRaisesTheAlarm: an index run that was still
// running at the acknowledgement may have recorded the file gone after it, so
// the alarm is raised.
func TestAFileThatLeftWhileTheAckRanRaisesTheAlarm(t *testing.T) {
	f := halfSyncedMirror(t)
	ctx := context.Background()
	f.remove(t, f.dest("a.txt"))
	if _, err := f.pushCrashing(t, func(call transportCall) bool {
		return call.op == "rename" && call.to == "pics/a.txt"
	}, crashBefore); err == nil {
		t.Fatal("push survived the crash")
	}
	f.remove(t, f.source("a.txt"))
	run, err := f.store.BeginIndexRun(ctx, store.RunKindIndex, f.volumeID(t), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"sub/b.txt", "c.txt"} {
		if err := f.store.TouchSeen(ctx, f.volumeID(t), rel, run); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.MarkMissing(ctx, f.volumeID(t), run); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RaiseDestinationAlarm(ctx, "usb", store.AlarmKindVerifyMismatch, "another loss", run); err != nil {
		t.Fatal(err)
	}
	ackAlarm(t, f.store, "usb")
	if err := f.store.FinishRun(ctx, run, store.RunStatusSuccess, "", 3); err != nil {
		t.Fatal(err)
	}

	f.mustPush(t)

	f.wantAlarm(t, true)
}

// otherVolume is a second volume, syncing to the same destination.
func (f *mirrorFixture) otherVolume(t *testing.T, name string) *mirrorFixture {
	t.Helper()
	other := *f
	other.src = filepath.Join(filepath.Dir(f.src), name)
	for _, d := range []string{other.src, filepath.Join(f.dst, name)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := volmark.Write(filepath.Join(f.dst, name), volmark.Marker{Volume: name}); err != nil {
		t.Fatal(err)
	}
	vol := *f.pair.Volume
	vol.Name, vol.Path = name, other.src
	other.pair.Volume = &vol
	return &other
}

// TestAnotherVolumesSyncRaisesNoAlarmForAFileStillHere: a push judges the
// lost copies of its own volume alone, whatever the others drop.
func TestAnotherVolumesSyncRaisesNoAlarmForAFileStillHere(t *testing.T) {
	f := halfSyncedMirror(t)
	f.remove(t, f.dest("a.txt"))
	if _, err := f.pushCrashing(t, func(call transportCall) bool {
		return call.op == "rename" && call.to == "pics/a.txt"
	}, crashBefore); err == nil {
		t.Fatal("push survived the crash")
	}
	docs := f.otherVolume(t, "docs")
	indexDocs := func() {
		if _, err := index.Index(context.Background(), f.store, docs.src, index.Options{Name: "docs"}); err != nil {
			t.Fatalf("index docs: %v", err)
		}
	}
	docs.write(t, "copy-of-a.txt", "first")
	indexDocs()
	f.remove(t, docs.source("copy-of-a.txt"))
	indexDocs()

	docs.mustPush(t)

	f.wantAlarm(t, false)
}

// statHook runs hook once, before the first Stat of name.
type statHook struct {
	transport
	name string
	once *gosync.Once
	hook func()
}

func (s statHook) Stat(ctx context.Context, name string) (entry, error) {
	if name == s.name {
		s.once.Do(s.hook)
	}
	return s.transport.Stat(ctx, name)
}

// TestSyncGoesOnPastACopyAVerifyPassMarkedMeanwhile: a verify pass that marks
// a copy lost while a sync holds its record leaves the sync to succeed.
func TestSyncGoesOnPastACopyAVerifyPassMarkedMeanwhile(t *testing.T) {
	f := offloadedMirror(t)
	f.loseOnlyCopy(t)
	f.write(t, "a.txt", "different")
	f.index(t)

	rep, err := f.pushVia(t, Options{}, func(tr transport) transport {
		return statHook{transport: tr, name: "pics/a.txt", once: &gosync.Once{}, hook: func() { f.verify(t) }}
	})

	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}
	f.wantAlarm(t, true)
	if warned(rep, "writes it again") || warned(rep, "now in alarm") {
		t.Errorf("warnings = %q, want the loss without a claim of raising or repairing it", rep.Warnings)
	}
}
