package agent

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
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

// TestStoppedPlanFillsTheDigests pins that a plan which fails after it took a
// file off the list leaves no digest unknown.
func TestStoppedPlanFillsTheDigests(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, ctx, "big/doc.md", []byte(firstVersion))
	blockMove(t, filepath.Join(f.vol.Path, HistoryDirName, "run-"+strconv.FormatInt(f.recvRun, 10), "big/doc.md"))

	if _, err := f.planOne(f.newSession(), "big/doc.md", secondVersion); err == nil {
		t.Fatal("the plan went through")
	}

	f.requireDigestsKnown(t)
}

// TestNewSessionFillsWhatAKilledAgentLeft pins that the next sync of a folder
// calculates the digests which a killed agent left unknown.
func TestNewSessionFillsWhatAKilledAgentLeft(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, ctx, "big/doc.md", []byte(firstVersion))
	if err := f.store.SupersedeLivePath(ctx, f.volID, f.recvRun, "big/doc.md"); err != nil {
		t.Fatal(err)
	}

	f.begin(t)

	f.requireDigestsKnown(t)
}

// TestCloseLosesOnlyTheRefusedFileOfAGroup pins that a file the index refuses
// costs no other file of the group it is written in.
func TestCloseLosesOnlyTheRefusedFileOfAGroup(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	taken := f.seedIndexedFile(t, ctx, "taken.bin", []byte("twelve bytes"))
	sess := f.newSession()
	for _, path := range []string{"a.txt", "b.txt", "c.txt"} {
		sum := blake3.Sum256([]byte(path))
		sess.dispositions[path] = &sessionEntry{disposition: syncproto.DispositionTransfer, blake3: sum[:], size: int64(len(path))}
	}
	sess.dispositions["refused.bin"] = &sessionEntry{disposition: syncproto.DispositionTransfer, blake3: taken, size: 999}

	committed, err := f.router.closeSession(ctx, sess, store.RunStatusSuccess, nil)
	if err == nil || committed != 3 {
		t.Errorf("close = (%d, %v), want three files and the refusal", committed, err)
	}
	for _, path := range []string{"a.txt", "b.txt", "c.txt"} {
		if _, err := f.store.GetByPath(ctx, f.volID, path); err != nil {
			t.Errorf("%s has no row: %v", path, err)
		}
	}
	f.requireDigestsKnown(t)
}
