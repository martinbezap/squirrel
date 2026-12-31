package sync

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	gosync "sync"
	"testing"

	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/store/storetest"
)

// atTakeBack runs during once, when the pass that carries it turns to the
// copies lost before, with every stored one looked at.
type atTakeBack struct {
	context.Context
	once   gosync.Once
	during func()
}

func (c *atTakeBack) Err() error {
	if calledFrom(".takeBackCopies") {
		c.once.Do(c.during)
	}
	return c.Context.Err()
}

// killedVerify runs a verify pass that is killed after it recorded what it
// found.
func (f *mirrorFixture) killedVerify(t *testing.T) {
	t.Helper()
	ctx, kill := context.WithCancel(context.Background())
	defer kill()
	if rep, err := VerifyRemote(&atTakeBack{Context: ctx, during: kill}, f.store, f.pair.Destination); err == nil {
		t.Fatalf("verify = %+v, want it killed", rep)
	}
}

func (f *mirrorFixture) ackRefused(t *testing.T) {
	t.Helper()
	if _, err := f.store.AcknowledgeDestinationAlarm(context.Background(), "usb", "tester", 0); !errors.Is(err, store.ErrUnreportedLoss) {
		t.Fatalf("verify clear-alarm = %v, want ErrUnreportedLoss", err)
	}
	f.wantAlarm(t, true)
}

// verifyNames runs one pass and checks which copies it names as missing.
func (f *mirrorFixture) verifyNames(t *testing.T, want ...string) RemoteVerifyReport {
	t.Helper()
	rep := f.verify(t)
	if got := slices.Sorted(slices.Values(rep.PathsMissing)); !slices.Equal(got, want) {
		t.Fatalf("verify names %q, want %q", got, want)
	}
	return rep
}

// TestAMirrorAckWaitsForAVerifyToNameWhatASyncFound: a sync finds a second
// copy gone after `verify` reported the first. `verify clear-alarm` changes nothing
// until a pass has named it.
func TestAMirrorAckWaitsForAVerifyToNameWhatASyncFound(t *testing.T) {
	f := offloadedMirror(t)
	f.loseOnlyCopy(t)
	f.verifyNames(t, "pics/a.txt")
	f.remove(t, f.dest("b.txt"))
	f.write(t, "b.txt", "edited")
	f.index(t)
	f.mustPush(t)

	f.ackRefused(t)

	f.verifyNames(t, "pics/b.txt")
	ackAlarm(t, f.store, "usb")
	f.verifyNames(t)
	f.wantAlarm(t, false)
}

// TestAMirrorAckWaitsAfterAKilledVerify: a pass killed after it recorded a
// loss named nothing, so the next one does.
func TestAMirrorAckWaitsAfterAKilledVerify(t *testing.T) {
	for name, older := range map[string]bool{"over an older alarm": true, "as the first loss": false} {
		t.Run(name, func(t *testing.T) {
			f := offloadedMirror(t)
			f.offload(t, "b.txt")
			if older {
				f.loseOnlyCopy(t)
				f.verifyNames(t, "pics/a.txt")
			}
			f.remove(t, f.dest("b.txt"))
			f.killedVerify(t)

			f.ackRefused(t)

			if level := f.statusLevel(t); level != status.LevelCritical {
				t.Errorf("status = %v, want red", level)
			}
			f.verifyNames(t, "pics/b.txt")
			ackAlarm(t, f.store, "usb")
			f.verifyNames(t)
			f.wantAlarm(t, false)
		})
	}
}

// TestAVerifyNamesTheLossesOfAMirrorThatLostEverything: with no stored copy
// left a pass still names what none has, and once it has, later ones only look
// for them.
func TestAVerifyNamesTheLossesOfAMirrorThatLostEverything(t *testing.T) {
	f := offloadedMirror(t)
	f.offload(t, "b.txt")
	f.loseOnlyCopy(t)
	f.remove(t, f.dest("b.txt"))
	f.killedVerify(t)
	f.ackRefused(t)

	rep := f.verifyNames(t, "pics/a.txt", "pics/b.txt")

	if rep.RunID == 0 || rep.Clean() {
		t.Errorf("verify = %+v, want a recorded pass with findings", rep)
	}
	ackAlarm(t, f.store, "usb")
	if rep := f.verifyNames(t); rep.PathsLost != 2 {
		t.Errorf("verify = %+v, want two copies on record as lost and nothing named", rep)
	}
	f.wantAlarm(t, false)
}

// TestVerifyCountsLostEarlierVersions: two versions of a path are lost, each
// replaced by a later one, and the copy at the path is damaged.
func TestVerifyCountsLostEarlierVersions(t *testing.T) {
	f := offloadedMirror(t)
	for _, body := range []string{"second", "third"} {
		f.remove(t, f.dest("b.txt"))
		f.write(t, "b.txt", body)
		f.index(t)
		f.mustPush(t)
	}
	if err := os.WriteFile(f.dest("b.txt"), []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := f.verify(t)

	if !slices.Equal(rep.PathsChanged, []string{"pics/b.txt"}) || len(rep.PathsMissing) != 2 ||
		!maps.Equal(rep.PathsEarlier, map[string]int{"pics/b.txt": 2}) {
		t.Errorf("verify = %+v, want the copy changed and two earlier versions missing", rep)
	}
}

// TestAPushThatWritesALostCopyAgainEndsTheWait: a copy that is back on the
// mirror blocks no acknowledgement.
func TestAPushThatWritesALostCopyAgainEndsTheWait(t *testing.T) {
	f := offloadedMirror(t)
	f.remove(t, f.dest("b.txt"))
	f.killedVerify(t)
	f.ackRefused(t)

	f.mustPush(t)

	ackAlarm(t, f.store, "usb")
}

// TestAHeldMirrorVerifyLeavesNoLossSilent: a pass held after it recorded a
// loss, its run ended from outside, blocks `verify clear-alarm` until it has named the
// loss.
func TestAHeldMirrorVerifyLeavesNoLossSilent(t *testing.T) {
	f := offloadedMirror(t)
	f.offload(t, "b.txt")
	f.loseOnlyCopy(t)
	f.verifyNames(t, "pics/a.txt")
	f.remove(t, f.dest("b.txt"))
	held := false

	rep, err := VerifyRemote(&atTakeBack{Context: context.Background(), during: func() {
		held = true
		f.ackRefused(t)
		if err := storetest.EndRunningRuns(context.Background(), f.store); err != nil {
			t.Fatal(err)
		}
		f.mustPush(t)
		f.ackRefused(t)
	}}, f.store, f.pair.Destination)

	if !held || !errors.Is(err, store.ErrAlreadyFinished) || !slices.Equal(rep.PathsMissing, []string{"pics/b.txt"}) {
		t.Fatalf("held = %t, verify = %+v, %v; want the loss named by a pass whose run had ended", held, rep, err)
	}
	ackAlarm(t, f.store, "usb")
}
