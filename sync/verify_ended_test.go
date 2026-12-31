package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	gosync "sync"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/store/storetest"
)

// atReadBack runs during once, when the pass or push that carries it has a
// mirror copy open and starts to read it.
type atReadBack struct {
	context.Context
	once   gosync.Once
	during func()
}

func (c *atReadBack) Err() error {
	if calledFrom(".readStored") && calledFrom(".ctxReader.Read") {
		c.once.Do(c.during)
	}
	return c.Context.Err()
}

// endRuns ends every running run from outside, as `runs fail` and an agent
// start do.
func endRuns(t *testing.T, s *store.Store) func() {
	return func() {
		if err := storetest.EndRunningRuns(context.Background(), s); err != nil {
			t.Error(err)
		}
	}
}

// TestAVerifyWhoseRunEndedStampsNothing: a pass is held after it read a copy
// that is back, and its run is ended. Going on, it vouches for nothing: the
// loss and the alarm stand.
func TestAVerifyWhoseRunEndedStampsNothing(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f := freed(t, threshold, false)
			putBack := f.loseArtifacts(t)
			f.verifyLost(t, false)
			putBack()

			rep, err := VerifyRemote(&atFirstRead{Context: context.Background(), during: endRuns(t, f.store)}, f.store, f.pair.Destination)

			if !errors.Is(err, store.ErrAlreadyFinished) || rep.Verified+rep.PacksVerified != 0 {
				t.Errorf("verify = %+v, %v; want a pass that stamped nothing", rep, err)
			}
			proofs, err := f.store.ContentProofKeysOn(context.Background(), "vault", []int64{f.row(t, "a.txt").ContentID})
			if err != nil || len(proofs) != 0 {
				t.Errorf("proofs = %v, %v; want none", proofs, err)
			}
			f.wantAlarm(t, true)
		})
	}
}

// TestAVerifyWhoseRunEndedStillRecordsALoss: what such a pass finds wrong takes
// the proof away and raises the alarm, or `offload` would go on trusting it.
func TestAVerifyWhoseRunEndedStillRecordsALoss(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f := freed(t, threshold, false)
			f.verifyLost(t, true)
			artifact := f.objectPath("alpha")
			if names := f.packFiles(t); len(names) == 1 {
				artifact = filepath.Join(f.dst, PacksDirName, names[0])
			}
			body, err := os.ReadFile(artifact)
			if err != nil {
				t.Fatal(err)
			}
			body[0] ^= 0xff
			overwrite(t, artifact, string(body))

			rep, err := VerifyRemote(&atFirstRead{Context: context.Background(), during: endRuns(t, f.store)}, f.store, f.pair.Destination)

			if !errors.Is(err, store.ErrAlreadyFinished) || len(rep.Mismatched)+len(rep.PackMismatched) != 1 {
				t.Errorf("verify = %+v, %v; want the change found", rep, err)
			}
			proofs, err := f.store.ContentProofKeysOn(context.Background(), "vault", []int64{f.row(t, "a.txt").ContentID})
			if err != nil || len(proofs) != 0 {
				t.Errorf("proofs = %v, %v; want none", proofs, err)
			}
			f.wantAlarm(t, true)
		})
	}
}

// TestAMirrorVerifyWhoseRunEndedStampsAndTakesBackNothing: the mirror's form of
// the same, for the copies the pass reads again and the lost one it finds back.
func TestAMirrorVerifyWhoseRunEndedStampsAndTakesBackNothing(t *testing.T) {
	f := offloadedMirror(t)
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verifyNames(t, "pics/a.txt")
	putBack()

	rep, err := VerifyRemote(&atReadBack{Context: context.Background(), during: endRuns(t, f.store)}, f.store, f.pair.Destination)

	if !errors.Is(err, store.ErrAlreadyFinished) || rep.PathsReread != 0 || rep.PathsBack != 0 {
		t.Errorf("verify = %+v, %v; want a pass that stamped and took back nothing", rep, err)
	}
	f.wantLost(t, 1)
	f.wantAlarm(t, true)
}

// TestAMirrorVerifyWhoseRunEndedStillRecordsALoss: a changed copy loses its
// proof and raises the alarm.
func TestAMirrorVerifyWhoseRunEndedStillRecordsALoss(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.verifyNames(t)
	f.damageQuietly(t, "b.txt")

	rep, err := VerifyRemote(&atReadBack{Context: context.Background(), during: endRuns(t, f.store)}, f.store, f.pair.Destination)

	if !errors.Is(err, store.ErrAlreadyFinished) || !slices.Equal(rep.PathsChanged, []string{"pics/b.txt"}) {
		t.Errorf("verify = %+v, %v; want the change found", rep, err)
	}
	f.requireVerified(t, "b.txt", false)
	f.wantAlarm(t, true)
}

// TestAPushWhoseRunEndedTakesNoCopyBack: a push ended from outside leaves a
// lost copy it finds back on record as lost, and keeps its bytes in history as
// it does with any it did not write.
func TestAPushWhoseRunEndedTakesNoCopyBack(t *testing.T) {
	f := offloadedMirror(t)
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verifyNames(t, "pics/a.txt")
	putBack()
	f.write(t, "a.txt", "edited")
	f.index(t)
	ended := false

	rep, err := f.handler(t).Push(&atReadBack{Context: context.Background(), during: func() {
		ended = true
		endRuns(t, f.store)()
	}}, Options{})

	if !ended || !warned(rep, "preserved at") {
		t.Fatalf("ended = %t, push = %v, %q; want the copy moved aside", ended, err, rep.Warnings)
	}
	f.wantLost(t, 1)
	f.wantAlarm(t, true)
}

// beforeClearing runs during once, when the pass that carries it has judged a
// standing alarm and begins to clear it. database/sql holds a lock of the
// pass's handle there, so during works through a handle of its own.
type beforeClearing struct {
	context.Context
	once   gosync.Once
	during func()
}

func (c *beforeClearing) Done() <-chan struct{} {
	if calledFrom(".ClearDestinationAlarm") {
		c.once.Do(c.during)
	}
	return c.Context.Done()
}

// beside is f through a second handle on its index, as another command has.
func (f *mirrorFixture) beside(t *testing.T) *mirrorFixture {
	t.Helper()
	s, err := store.Open(f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	other := *f
	other.store = s
	return &other
}

// TestAMirrorAlarmStaysForACopyLostWhileItIsCleared: a sync finds a copy gone
// after a clean pass judged the alarm and before it cleared it.
func TestAMirrorAlarmStaysForACopyLostWhileItIsCleared(t *testing.T) {
	f := offloadedMirror(t)
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verifyNames(t, "pics/a.txt")
	putBack()
	other, synced := f.beside(t), false

	rep, err := VerifyRemote(&beforeClearing{Context: context.Background(), during: func() {
		synced = true
		other.remove(t, other.dest("b.txt"))
		other.write(t, "b.txt", "edited")
		other.index(t)
		other.mustPush(t)
	}}, f.store, f.pair.Destination)

	if err != nil || !synced || rep.AlarmCleared || !strings.Contains(rep.AlarmKept, `"pics/b.txt"`) {
		t.Errorf("synced = %t, verify = %+v, %v; want the alarm kept for b.txt", synced, rep, err)
	}
	f.wantAlarm(t, true)
}

// TestAResetKeepsItsAlarmWhileAPassIsAboutToClearIt: the alarm a reset leaves
// behind is the operator's to end.
func TestAResetKeepsItsAlarmWhileAPassIsAboutToClearIt(t *testing.T) {
	f := offloadedMirror(t)
	putBack := f.setAside(t, f.dest("a.txt"))
	f.verifyNames(t, "pics/a.txt")
	putBack()
	other := f.beside(t)

	rep, err := VerifyRemote(&beforeClearing{Context: context.Background(), during: func() {
		if _, _, err := other.store.ResetDestination(context.Background(), "usb"); err != nil {
			t.Error(err)
		}
	}}, f.store, f.pair.Destination)

	if err != nil || rep.AlarmCleared {
		t.Errorf("verify = %+v, %v; want the alarm kept", rep, err)
	}
	f.wantAlarm(t, true)
}
