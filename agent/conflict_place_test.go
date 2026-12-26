package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// requireMarkNames asserts that the contested mark of doc.md names place, and
// that the version written on the hub lies there.
func (f *preStageFixture) requireMarkNames(t *testing.T, place string) {
	t.Helper()
	latch, err := f.store.GetContestedPath(context.Background(), f.volID, "doc.md")
	if err != nil || latch.PreservedAtPath != place {
		t.Errorf("mark = (%q, %v), want %q", latch.PreservedAtPath, err, place)
	}
	if got, err := os.ReadFile(filepath.Join(f.vol.Path, place)); string(got) != secondVersion {
		t.Errorf("%q holds (%q, %v), want the version from the hub", place, got, err)
	}
}

func (f *preStageFixture) preservedPlace() string {
	return ConflictsDirName + "/run-" + strconv.FormatInt(f.recvRun, 10) + "/doc.md"
}

// TestMarkNamesACopyWhichWasNeverRecorded pins the place of a conflict whose
// agent stopped between the move and the record.
func TestMarkNamesACopyWhichWasNeverRecorded(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedLocalWrite(t, ctx, "doc.md", []byte(secondVersion))
	f.seedLocalWrite(t, ctx, f.preservedPlace(), []byte("a row in the way"))

	if _, err := f.planOne(f.newSession(), "doc.md", "third version"); err == nil {
		t.Fatal("the plan went through")
	}

	f.requireMarkNames(t, f.preservedPlace())
}

// TestMarkFollowsACopyWhichALaterSyncMoved pins the place of a conflict whose
// agent stopped right after the freeze: unnamed while nothing has moved, then
// where the next sync puts the old version.
func TestMarkFollowsACopyWhichALaterSyncMoved(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedLocalWrite(t, ctx, "doc.md", []byte(secondVersion))
	if err := f.store.FinishRun(ctx, f.recvRun, store.RunStatusFailed, "ended by hand", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.planOne(f.newSession(), "doc.md", "third version"); err == nil {
		t.Fatal("the plan went through")
	}

	refused, err := f.planOne(f.freshSession(t, syncproto.ProtocolVersionContested), "doc.md", "fourth version")
	if err != nil || len(refused.Contested) != 1 || refused.Contested[0].PreservedAtPath != "" {
		t.Errorf("contested = (%+v, %v), want no place while the old version has not moved", refused.Contested, err)
	}
	plan, err := f.planOne(f.freshSession(t, syncproto.ProtocolVersionContested), "doc.md", "third version")
	if err != nil || len(plan.Conflicts) != 1 {
		t.Fatalf("plan = (%+v, %v), want the conflict", plan.Conflicts, err)
	}

	f.requireMarkNames(t, plan.Conflicts[0].PreservedAtPath)
}
