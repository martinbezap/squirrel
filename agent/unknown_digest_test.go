package agent

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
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
