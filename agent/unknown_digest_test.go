package agent

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/mbertschler/squirrel/syncproto"
)

// requireDigestsKnown asserts that the volume has every folder digest, and each
// one matches the listed files. An unknown digest travels up to the root.
func (f *preStageFixture) requireDigestsKnown(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	root, err := f.store.GetFolderByPath(ctx, f.volID, "")
	if err != nil || root.DeepBlake3 == nil {
		t.Errorf("root digest = (%x, %v), want it known", root.DeepBlake3, err)
	}
	diverged, err := f.store.CheckFolderHashes(ctx, f.volID)
	if err != nil || len(diverged) != 0 {
		t.Errorf("folder check = (%+v, %v), want consistent", diverged, err)
	}
}

// refuseNewRows has the store refuse every new file row of the fixture's run,
// which stops a plan after it moved a file into the history.
func (f *preStageFixture) refuseNewRows(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER no_new_rows BEFORE INSERT ON files
		WHEN NEW.first_seen_run_id = %d BEGIN SELECT RAISE(ABORT, 'no room'); END`, f.recvRun)); err != nil {
		t.Fatal(err)
	}
}

// TestStoppedPlanFillsTheDigests pins that a plan which fails after it took a
// file off the list leaves no digest unknown.
func TestStoppedPlanFillsTheDigests(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedLocalWrite(t, ctx, "big/doc.md", []byte(firstVersion))
	f.refuseNewRows(t)

	entry := planEntry("big/doc.md", secondVersion)
	entry.Agreed = blakeHex([]byte(firstVersion))
	if _, err := f.router.planSession(ctx, f.newSession(), []syncproto.IndexEntry{entry}, false); err == nil {
		t.Fatal("the plan went through")
	}

	f.requireDigestsKnown(t)
}

// TestNextSyncFillsWhatAKilledAgentLeft pins that the sync after a killed agent
// leaves no digest unknown, also when its plan has nothing to send.
func TestNextSyncFillsWhatAKilledAgentLeft(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, ctx, "big/doc.md", []byte(firstVersion))
	if err := f.store.SupersedeLivePath(ctx, f.volID, f.recvRun, "big/doc.md"); err != nil {
		t.Fatal(err)
	}

	if _, err := f.router.planSession(ctx, f.newSession(), nil, false); err != nil {
		t.Fatal(err)
	}

	f.requireDigestsKnown(t)
}
