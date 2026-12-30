package status

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// setAside lists a copy of a file in the history, as a sync leaves a replaced one.
func (p presence) setAside(name string) {
	p.t.Helper()
	body, err := os.ReadFile(filepath.Join(p.root, name))
	if err != nil {
		p.t.Fatal(err)
	}
	dir := filepath.Join(p.root, ".squirrel-history", "run-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
		p.t.Fatal(err)
	}
	p.index()
}

func (p presence) wantOldVersions(want string) {
	p.t.Helper()
	rep, err := Build(context.Background(), p.s, p.cfg)
	if err != nil {
		p.t.Fatalf("Build: %v", err)
	}
	if got := OldVersionsLabel(rep.Volumes[0]); got != want {
		p.t.Errorf("line = %q, want %q", got, want)
	}
}

func TestOldVersionsThatWaitAreCounted(t *testing.T) {
	p := newPresence(t)
	vol := p.cfg.Volumes["photos"]
	p.wantOldVersions("")
	p.setAside("a.txt")
	size := HumanBytes(p.row("a.txt").SizeBytes)
	waits := "1 old file(s) wait in .squirrel-history (" + size + ")"

	vol.KeepReplacedFor = time.Hour
	p.wantOldVersions(waits)

	vol.KeepReplacedFor = time.Nanosecond
	p.wantOldVersions(waits + ", 1 of them longer than 1ns")

	vol.KeepReplacedFor = 0
	p.wantOldVersions(waits)

	p.receive("phone", "newer.jpg", "phone", 10)
	p.wantOldVersions("")
}

// A file that waits to be removed holds no freed file. One in the history of a
// machine that others sync to stays for good, and does.
func TestAWaitingFileHoldsNoFreedFile(t *testing.T) {
	p := newPresence(t)
	p.setAside("a.txt")
	p.free("a.txt")
	p.wantUnheld(1, "a.txt")

	p.receive("phone", "newer.jpg", "phone", 10)
	p.wantUnheld(0, "")
}
