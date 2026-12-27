package sync

import (
	"os"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// lostThenReplaced is a mirror that lost the copy of the offloaded a.txt, as a
// verify pass recorded, while a new file took the path on this machine. putBack
// returns the lost copy.
func lostThenReplaced(t *testing.T, backend mirrorBackend) (f *mirrorFixture, putBack func()) {
	t.Helper()
	f = setupMirrorFixtureOn(t, backend)
	f.write(t, "a.txt", "first")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "a.txt")
	putBack = f.setAside(t, f.dest("a.txt"))
	f.verify(t)
	f.write(t, "a.txt", "different")
	f.index(t)
	return f, putBack
}

// TestSyncPutsACopyThatIsBackOnRecordInHistory: a sync that moves a lost copy
// aside moves it as the version it is, which the next verify pass counts.
func TestSyncPutsACopyThatIsBackOnRecordInHistory(t *testing.T) {
	for _, backend := range mirrorBackends {
		t.Run(backend.name, func(t *testing.T) {
			f, putBack := lostThenReplaced(t, backend)
			putBack()

			push := f.mustPush(t)

			if got := f.rowsAt(t, "a.txt"); !slices.Equal(got, []string{store.RemotePathDisplaced, store.RemotePathLive}) {
				t.Fatalf("rows = %v, want the old version displaced and the new one live", got)
			}
			moved, err := os.ReadFile(f.onDisk(historyName("pics", push.RunID, "a.txt")))
			if err != nil || string(moved) != "first" {
				t.Fatalf("history holds %q, %v; want the old version", moved, err)
			}
			if rep := f.verify(t); !rep.Clean() || !rep.AlarmCleared {
				t.Errorf("verify = %+v, want a clean pass that clears the alarm", rep)
			}
		})
	}
}

// TestSyncLeavesAnotherFileAtALostPlaceUnrecorded: bytes of the same size and
// mtime as the lost version move aside without a record, and the loss stands.
func TestSyncLeavesAnotherFileAtALostPlaceUnrecorded(t *testing.T) {
	f, putBack := lostThenReplaced(t, localBackend)
	putBack()
	overwrite(t, f.dest("a.txt"), "FIRST")

	f.mustPush(t)

	f.wantLost(t, 1)
	f.wantAlarm(t, true)
}
