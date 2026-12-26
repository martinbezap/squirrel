package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// asAnOlderVersionLeftIt leaves arch the way an older version recorded a push
// of its mirror or kopia repository: a successful sync and evidence for the
// whole volume by method, and no record per file. A shallow push has no method
// and left no evidence.
func (f *resetFixture) asAnOlderVersionLeftIt(method string) {
	f.t.Helper()
	ctx := context.Background()
	s := f.store()
	if _, _, err := s.ResetDestination(ctx, "arch"); err != nil {
		f.t.Fatalf("ResetDestination: %v", err)
	}
	v, err := s.GetOrCreateVolume(ctx, f.volumeDir)
	if err != nil {
		f.t.Fatalf("GetOrCreateVolume: %v", err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		f.t.Fatalf("GetSelfNode: %v", err)
	}
	run, blocker, err := s.BeginSyncRunIfClear(ctx, store.SyncRunSpec{VolumeID: v.ID, Destination: "arch"})
	if err != nil || blocker != nil {
		f.t.Fatalf("BeginSyncRunIfClear: err=%v blocker=%+v", err, blocker)
	}
	if err := s.FinishRun(ctx, run, store.RunStatusSuccess, "", 0); err != nil {
		f.t.Fatalf("FinishRun: %v", err)
	}
	if method == "" {
		return
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, "arch", self.ID, run, method, false); err != nil {
		f.t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
	}
}

// TestCLIDestinationResetKeepsAnOlderMirrorsOffloadedFiles: the reset names the
// files an older mirror may hold, its commands bring them back, and it passes
// then.
func TestCLIDestinationResetKeepsAnOlderMirrorsOffloadedFiles(t *testing.T) {
	f := newResetFixture(t, "mirror")
	f.asAnOlderVersionLeftIt(store.VerifyMethodChecksum)

	out := f.refused("--yes")
	for _, want := range []string{`2 offloaded file(s), 31 B, may be on "arch"`, "    one.txt\n", "    two.txt\n",
		"squirrel restore pics --from arch --in-place"} {
		if !strings.Contains(out, want) {
			t.Fatalf("refusal lacks %q:\n%s", want, out)
		}
	}
	f.run("index", "pics")
	f.run("restore", "pics", "--from", "arch", "--in-place")
	f.run("index", "pics")
	f.run("destination", "reset", "arch", "--yes")
}

// TestCLIDestinationResetAfterOnlyShallowPushes: an older version's shallow
// push recorded nothing to clear, the reset names the files anyway, and giving
// them up records the reset.
func TestCLIDestinationResetAfterOnlyShallowPushes(t *testing.T) {
	f := newResetFixture(t, "mirror")
	f.asAnOlderVersionLeftIt("")

	out := f.refused("--yes")
	for _, want := range []string{"one.txt", "two.txt", "squirrel restore pics --from arch --in-place"} {
		if !strings.Contains(out, want) {
			t.Fatalf("refusal lacks %q:\n%s", want, out)
		}
	}
	if out := f.run("destination", "reset", "arch", "--yes", "--forget-offloaded"); !strings.Contains(out, `reset destination "arch" (run `) {
		t.Fatalf("giving the files up recorded no reset:\n%s", out)
	}
	if out := f.run("destination", "reset", "arch", "--yes"); !strings.Contains(out, "nothing to reset") {
		t.Fatalf("a second reset:\n%s", out)
	}
}

// TestCLIDestinationResetAfterAPushToAnEmptyRoot: a mirror synced into an
// empty folder without a reset records its new files, and the offloaded ones
// still count, because only the folder before it has them.
func TestCLIDestinationResetAfterAPushToAnEmptyRoot(t *testing.T) {
	f := newResetFixture(t, "mirror")
	f.asAnOlderVersionLeftIt(store.VerifyMethodChecksum)
	if err := os.Rename(filepath.Join(f.dir, "arch"), filepath.Join(f.dir, "arch-before")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(f.volumeDir, "three.txt"), "third fake file")
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "arch", "--init")

	if out := f.refused("--yes"); !strings.Contains(out, "one.txt") || !strings.Contains(out, "two.txt") {
		t.Fatalf("refusal lacks the offloaded files:\n%s", out)
	}
}

// TestCLIDestinationResetOfAKopiaRepository: squirrel restore can't read kopia,
// so the refusal prints no such command.
func TestCLIDestinationResetOfAKopiaRepository(t *testing.T) {
	f := newResetFixture(t, "mirror")
	f.asAnOlderVersionLeftIt(store.VerifyMethodKopia)
	writeTestFile(t, f.configPath, fmt.Sprintf(
		"db = %q\n\n[volumes.pics]\npath = %q\nsync_to = [\"arch\"]\n\n[destinations.arch]\ntype = \"kopia\"\nroot = %q\npassword = \"fake\"\n",
		f.dbPath, f.volumeDir, filepath.Join(f.dir, "repository")))

	out := f.refused("--yes")
	for _, want := range []string{"one.txt", "two.txt", "with kopia itself", "squirrel index pics", "--forget-offloaded"} {
		if !strings.Contains(out, want) {
			t.Fatalf("refusal lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "squirrel restore pics") {
		t.Fatalf("refusal prints a restore that can't read kopia:\n%s", out)
	}
}
