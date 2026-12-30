package sync

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	gosync "sync"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// offloadedPacked is a packed destination holding the only copy of a.txt, as
// an object under threshold "1B" and in a pack under "8B".
func offloadedPacked(t *testing.T, threshold string) *nativeContentFixture {
	t.Helper()
	f, _ := pushed(t, threshold, map[string]string{"a.txt": "alpha"})
	offloadFile(t, f.store, f.volumeID(t), f.src, "a.txt")
	return f
}

// loseArtifacts moves every object and pack off the root, leaving the
// placement maps, and returns how to put them back.
func (f *nativeContentFixture) loseArtifacts(t *testing.T) (putBack func()) {
	t.Helper()
	var names []string
	for _, name := range f.packFiles(t) {
		names = append(names, filepath.Join(PacksDirName, name))
	}
	objects, err := os.ReadDir(f.atDestination(ObjectsDirName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range objects {
		names = append(names, filepath.Join(ObjectsDirName, e.Name()))
	}
	aside := t.TempDir()
	for _, name := range names {
		if err := os.Rename(f.atDestination(name), filepath.Join(aside, filepath.Base(name))); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		for _, name := range names {
			if err := os.Rename(filepath.Join(aside, filepath.Base(name)), f.atDestination(name)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func (f *nativeContentFixture) wantAlarm(t *testing.T, want bool) {
	t.Helper()
	_, err := f.store.GetDestinationAlarm(context.Background(), "vault")
	if got := err == nil; got != want || (err != nil && !store.IsNotFound(err)) {
		t.Fatalf("alarm standing = %t (%v), want %t", got, err, want)
	}
}

func (f *nativeContentFixture) statusLevel(t *testing.T) status.Level {
	t.Helper()
	_, content := f.keyFile(t)
	recordKitCheck(t, f.store, content)
	report, err := status.Build(context.Background(), f.store, &config.Config{
		Path:         filepath.Join(filepath.Dir(f.pair.Destination.KeyFile), "config.toml"),
		Volumes:      map[string]*config.Volume{"pics": f.pair.Volume},
		Destinations: map[string]*config.Destination{"vault": f.pair.Destination},
	})
	if err != nil || len(report.Volumes) != 1 {
		t.Fatalf("status = %+v, %v; want one volume", report.Volumes, err)
	}
	return report.Volumes[0].Level()
}

var packedShapes = map[string]string{"an object": "1B", "a pack": "8B"}

// TestSyncRaisesTheAlarmForALostPackedContent: a sync that finds the only
// copy of an offloaded file gone latches the alarm and names the file, and a
// `verify clear-alarm` after a verify pass holds through the syncs that follow.
func TestSyncRaisesTheAlarmForALostPackedContent(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f := offloadedPacked(t, threshold)
			f.loseArtifacts(t)

			rep := f.mustPush(t)

			f.wantAlarm(t, true)
			if !warned(rep, "pics/a.txt") || !warned(rep, "now in alarm") || !warned(rep, "`squirrel verify clear-alarm vault`") {
				t.Errorf("warnings = %q, want the lost file, the alarm and the way out", rep.Warnings)
			}
			if level := f.statusLevel(t); level != status.LevelCritical {
				t.Errorf("status = %v, want red", level)
			}
			f.verify(t)
			ackAlarm(t, f.store, "vault")
			f.mustPush(t)
			f.mustPush(t)
			f.wantAlarm(t, false)
		})
	}
}

// TestARefusedPackedSyncStillRaisesTheAlarm: a push refused for a present
// file withdraws the proofs of the offloaded ones too. It counts both in one
// alarm, raised once.
func TestARefusedPackedSyncStillRaisesTheAlarm(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f := offloadedPacked(t, threshold)
			f.write(t, "b.txt", "beta")
			f.index(t)
			f.mustPush(t)
			f.loseArtifacts(t)

			rep, err := f.push(t, Options{})

			if !errors.Is(err, ErrRefused) {
				t.Fatalf("push = %v, want it refused", err)
			}
			f.wantAlarm(t, true)
			if !warned(rep, "lost its copy of 2 content(s)") {
				t.Errorf("warnings = %q, want both lost contents counted", rep.Warnings)
			}
			f.verify(t)
			ackAlarm(t, f.store, "vault")
			if _, err := f.push(t, Options{}); !errors.Is(err, ErrRefused) {
				t.Fatalf("second push = %v, want it refused", err)
			}
			f.wantAlarm(t, false)
		})
	}
}

// TestARefusedPackedSyncAlarmsForAFileStillHere: the push takes the proof of
// a present file's lost object too, and sends the object to the root no more,
// so the alarm stands after the file is deleted and a sync succeeds.
func TestARefusedPackedSyncAlarmsForAFileStillHere(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f, _ := pushed(t, threshold, map[string]string{"a.txt": "alpha"})
			f.loseArtifacts(t)

			rep, err := f.push(t, Options{})

			if !errors.Is(err, ErrRefused) || !warned(rep, "pics/a.txt") {
				t.Fatalf("push = %v, warnings %q; want it refused and the file named", err, rep.Warnings)
			}
			f.wantAlarm(t, true)
			f.remove(t, "a.txt")
			f.index(t)
			f.mustPush(t)
			f.wantAlarm(t, true)
			if level := f.statusLevel(t); level != status.LevelCritical {
				t.Errorf("status = %v, want red", level)
			}
			f.verify(t)
			ackAlarm(t, f.store, "vault")
			f.mustPush(t)
			f.wantAlarm(t, false)
		})
	}
}

// TestAVerifyPassEndsTheAlarmOnceTheArtifactIsBack: the right root put back,
// a clean pass ends the alarm a refused push raised.
func TestAVerifyPassEndsTheAlarmOnceTheArtifactIsBack(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f, _ := pushed(t, threshold, map[string]string{"a.txt": "alpha"})
			putBack := f.loseArtifacts(t)
			if _, err := f.push(t, Options{}); !errors.Is(err, ErrRefused) {
				t.Fatalf("push = %v, want it refused", err)
			}
			f.wantAlarm(t, true)
			putBack()

			if rep := f.verify(t); !rep.Clean() || !rep.AlarmCleared {
				t.Fatalf("verify = %+v, want a clean pass that ends the alarm", rep)
			}

			f.mustPush(t)
			f.wantAlarm(t, false)
			if level := f.statusLevel(t); level == status.LevelCritical {
				t.Error("status is still red")
			}
		})
	}
}

// TestADryRunRaisesNoAlarm: a dry run leaves the proof standing for the push
// that raises the alarm.
func TestADryRunRaisesNoAlarm(t *testing.T) {
	f := offloadedPacked(t, "1B")
	f.loseArtifacts(t)

	if _, err := f.push(t, Options{DryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}

	f.wantAlarm(t, false)
	f.mustPush(t)
	f.wantAlarm(t, true)
}

// TestALossAndItsAlarmAreOneWrite: a push interrupted while it records a loss
// leaves neither the loss nor the alarm, so the next one finds both. The alarm
// is made to fail.
func TestALossAndItsAlarmAreOneWrite(t *testing.T) {
	f := offloadedPacked(t, "1B")
	f.loseArtifacts(t)
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER no_alarm BEFORE INSERT ON destination_alarms
		BEGIN SELECT RAISE(ABORT, 'interrupted'); END`); err != nil {
		t.Fatal(err)
	}

	if _, err := f.push(t, Options{}); err == nil {
		t.Fatal("push succeeded, want the alarm to fail")
	}
	var withdrawn int
	if err := db.QueryRow(`SELECT COUNT(*) FROM remote_objects WHERE verified_at_ns IS NULL OR lost_run_id IS NOT NULL`).Scan(&withdrawn); err != nil || withdrawn != 0 {
		t.Errorf("records without their proof = %d, %v; want none without the alarm", withdrawn, err)
	}

	if _, err := db.Exec(`DROP TRIGGER no_alarm`); err != nil {
		t.Fatal(err)
	}
	f.mustPush(t)
	f.wantAlarm(t, true)
}

// atPackSweep runs during once, when the pass that carries it starts to read
// the packs, with every object checked and stamped.
type atPackSweep struct {
	context.Context
	once   gosync.Once
	during func()
}

func (c *atPackSweep) Err() error {
	if calledFrom(".verifyPacks") {
		c.once.Do(c.during)
	}
	return c.Context.Err()
}

// atFirstRead runs during once, when the pass that carries it has a recorded
// file open and starts to read it.
type atFirstRead struct {
	context.Context
	once   gosync.Once
	during func()
}

func (c *atFirstRead) Err() error {
	if calledFrom(".transportChecksums.hash") && calledFrom(".ctxReader.Read") {
		c.once.Do(c.during)
	}
	return c.Context.Err()
}

// calledFrom reports whether a function whose name ends in suffix is on the
// stack.
func calledFrom(suffix string) bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for more := true; more; {
		var frame runtime.Frame
		frame, more = frames.Next()
		if strings.HasSuffix(frame.Function, suffix) {
			return true
		}
	}
	return false
}

// TestAVerifyPassKeepsTheAlarmOverWhatASyncFoundGoneMeanwhile: an object goes
// after the pass stamped it, and a sync finds that before the pass ends. The
// pass leaves the alarm, whether that sync raised it or it stood before, and a
// later pass ends it once the object is back.
func TestAVerifyPassKeepsTheAlarmOverWhatASyncFoundGoneMeanwhile(t *testing.T) {
	const large = "more than eight bytes"
	for name, stoodBefore := range map[string]bool{"raised during the pass": false, "standing before it": true} {
		t.Run(name, func(t *testing.T) {
			f, _ := pushed(t, "8B", map[string]string{"large.txt": large, "small.txt": "beta"})
			offloadFile(t, f.store, f.volumeID(t), f.src, "large.txt")
			object, aside := f.objectPath(large), filepath.Join(t.TempDir(), "object")
			move := func(from, to string) {
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
			}
			lose := func() {
				move(object, aside)
				f.mustPush(t)
				f.wantAlarm(t, true)
			}
			if stoodBefore {
				lose()
				move(aside, object)
			}

			rep, err := VerifyRemote(&atPackSweep{Context: context.Background(), during: lose}, f.store, f.pair.Destination)

			if err != nil || !rep.Clean() || rep.Unchecked != 0 {
				t.Fatalf("verify = %+v, %v; want a clean pass that checked everything", rep, err)
			}
			if rep.AlarmCleared || !strings.Contains(rep.AlarmKept, "`squirrel verify vault`") {
				t.Errorf("cleared = %t, kept = %q; want the alarm kept and what to run", rep.AlarmCleared, rep.AlarmKept)
			}
			f.mustPush(t)
			f.wantAlarm(t, true)
			move(aside, object)
			if rep := f.verify(t); !rep.Clean() || !rep.AlarmCleared {
				t.Fatalf("next verify = %+v, want a clean pass that ends the alarm", rep)
			}
		})
	}
}

// TestTheRightRootAndOnePassEndTheAlarmOfAnOlderOne: a push onto an older copy
// of the root raises the alarm and is then refused for the missing history,
// which withdraws every proof. One pass over the right root gives them all
// back.
func TestTheRightRootAndOnePassEndTheAlarmOfAnOlderOne(t *testing.T) {
	for name, encrypted := range map[string]bool{"packed": false, "encrypted": true} {
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, "8B")
			if encrypted {
				f.emptyRoot(t)
			}
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustInit(t)
			older, right := t.TempDir(), filepath.Join(t.TempDir(), "root")
			if err := os.CopyFS(older, os.DirFS(f.dst)); err != nil {
				t.Fatal(err)
			}
			f.write(t, "b.txt", "beta")
			f.index(t)
			f.mustPush(t)
			offloadFile(t, f.store, f.volumeID(t), f.src, "b.txt")
			move := func(from, to string) {
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
			}
			move(f.dst, right)
			move(older, f.dst)
			if _, err := f.push(t, Options{}); !errors.Is(err, ErrRefused) {
				t.Fatalf("push = %v, want it refused", err)
			}
			f.wantAlarm(t, true)

			move(f.dst, older)
			move(right, f.dst)

			if rep := f.verify(t); !rep.Clean() || !rep.AlarmCleared {
				t.Fatalf("verify = %+v, want a clean pass that ends the alarm", rep)
			}
			f.mustPush(t)
			f.wantAlarm(t, false)
		})
	}
}
