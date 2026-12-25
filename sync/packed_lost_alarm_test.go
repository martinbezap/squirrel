package sync

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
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

// loseArtifacts removes every object and pack at the root, and leaves the
// placement maps.
func (f *nativeContentFixture) loseArtifacts(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(f.atDestination(ObjectsDirName)); err != nil {
		t.Fatal(err)
	}
	for _, name := range f.packFiles(t) {
		if err := os.Remove(f.atDestination(PacksDirName, name)); err != nil {
			t.Fatal(err)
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
	report, err := status.Build(context.Background(), f.store, &config.Config{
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
// copy of an offloaded file gone latches the alarm and names the file, and
// `verify ack` holds through the syncs that follow.
func TestSyncRaisesTheAlarmForALostPackedContent(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f := offloadedPacked(t, threshold)
			f.loseArtifacts(t)

			rep := f.mustPush(t)

			f.wantAlarm(t, true)
			if !warned(rep, "pics/a.txt") || !warned(rep, "now in alarm") || !warned(rep, "`squirrel verify ack vault`") {
				t.Errorf("warnings = %q, want the lost file, the alarm and the way out", rep.Warnings)
			}
			if level := f.statusLevel(t); level != status.LevelCritical {
				t.Errorf("status = %v, want red", level)
			}
			ackAlarm(t, f.store, "vault")
			f.mustPush(t)
			f.mustPush(t)
			f.wantAlarm(t, false)
		})
	}
}

// TestARefusedPackedSyncStillRaisesTheAlarm: a push refused for a present
// file withdraws the proofs of the offloaded ones too, so it raises their
// alarm, once.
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
			if !warned(rep, "pics/a.txt") {
				t.Errorf("warnings = %q, want the lost file", rep.Warnings)
			}
			ackAlarm(t, f.store, "vault")
			if _, err := f.push(t, Options{}); !errors.Is(err, ErrRefused) {
				t.Fatalf("second push = %v, want it refused", err)
			}
			f.wantAlarm(t, false)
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

// TestTheAlarmIsRaisedBeforeTheProofIsWithdrawn: a push interrupted between
// the two leaves the alarm standing. The withdrawal is made to fail.
func TestTheAlarmIsRaisedBeforeTheProofIsWithdrawn(t *testing.T) {
	f := offloadedPacked(t, "1B")
	f.loseArtifacts(t)
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER keep_proof BEFORE UPDATE ON remote_objects
		BEGIN SELECT RAISE(ABORT, 'interrupted'); END`); err != nil {
		t.Fatal(err)
	}

	if _, err := f.push(t, Options{}); err == nil {
		t.Fatal("push succeeded, want the withdrawal to fail")
	}

	f.wantAlarm(t, true)
}

// TestSyncAlarmsForALostContentAnotherVolumeStillHolds: the alarm is about
// what the destination lost of what the pushed volume can't send again, so a
// copy of the content in another volume leaves it standing.
func TestSyncAlarmsForALostContentAnotherVolumeStillHolds(t *testing.T) {
	f := offloadedPacked(t, "1B")
	docs := t.TempDir()
	if err := os.WriteFile(filepath.Join(docs, "copy.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Index(context.Background(), f.store, docs, index.Options{Name: "docs"}); err != nil {
		t.Fatalf("index docs: %v", err)
	}
	f.loseArtifacts(t)

	f.mustPush(t)

	f.wantAlarm(t, true)
}
