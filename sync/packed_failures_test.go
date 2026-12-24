package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// wantNothingPacked asserts that no pack reached its name and that rel's
// content is recorded in none.
func (f *nativeContentFixture) wantNothingPacked(t *testing.T, rel string) {
	t.Helper()
	entries, err := os.ReadDir(f.atDestination(PacksDirName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read %s/: %v", PacksDirName, err)
	}
	if len(entries) != 0 {
		t.Fatalf("%s/ holds %v, want nothing", PacksDirName, entries)
	}
	if _, err := f.store.GetPackMember(context.Background(), f.row(t, rel).ContentID, "vault"); !store.IsNotFound(err) {
		t.Fatalf("GetPackMember %s = %v, want no record", rel, err)
	}
}

// TestPackedDriftedSmallFileIsNeverPacked: a small file whose bytes changed
// since indexing, at the same size and modification time, fails the pack
// being built.
func TestPackedDriftedSmallFileIsNeverPacked(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	src := filepath.Join(f.src, "a.txt")
	indexed, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "a.txt", "ALPHA")
	if err := os.Chtimes(src, indexed.ModTime(), indexed.ModTime()); err != nil {
		t.Fatal(err)
	}

	rep, err := f.push(t, Options{})
	if !errors.Is(err, errContentDrift) || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want a drift refusal", rep.Status, err)
	}
	f.wantNothingPacked(t, "a.txt")
}

// TestPackedPackThatFailedToLandIsNotRecorded: a push whose pack never
// reaches its name fails and records nothing of it, so the next push packs
// the content again.
func TestPackedPackThatFailedToLandIsNotRecorded(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "alpha")
	f.index(t)

	rep, err := f.pushRefusing(t, func(op, name string) bool {
		return op == "rename" && strings.HasPrefix(name, PacksDirName+"/") && !strings.HasPrefix(name, PacksDirName+"/"+packMapPrefix)
	})
	if !errors.Is(err, errRefusedCall) || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want a failed landing", rep.Status, err)
	}
	f.wantNothingPacked(t, "a.txt")

	if retry := f.mustPush(t); retry.Transfer.Transferred != 1 {
		t.Fatalf("retry transferred %d, want the pack", retry.Transfer.Transferred)
	}
}

// TestPackedReadBackRefusesBytesTheDiskChanged: a staged pack that reads
// back as other bytes than were sent is never renamed onto its name.
func TestPackedReadBackRefusesBytesTheDiskChanged(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "alpha")
	f.index(t)

	rep, err := f.pushVia(t, func(tr transport) transport { return corruptingTransport{tr} })
	if !errors.Is(err, errReadBackMismatch) || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want a read-back mismatch", rep.Status, err)
	}
	f.wantNothingPacked(t, "a.txt")
	f.mustPush(t)
}
