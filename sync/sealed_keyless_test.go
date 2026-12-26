package sync

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An object or pack whose key the key file lacks is a finding of its own: the
// pass runs to its end, raises the alarm and keeps the proof of the stored
// bytes, so offload takes the file again as soon as the key is back.
func TestVerifyReportsWhatTheKeyFileHasNoKeyFor(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		_, first := f.keyFile(t)
		second := f.addKey(t)
		_, both := f.keyFile(t)
		f.write(t, "lone-later.txt", strings.Repeat("stored for the second key\n", 8))
		f.write(t, "shared-later.txt", "packed, second key\n")
		f.index(t)
		f.mustPush(t)

		f.useKeyFile(t, first)
		rep := f.verify(t)
		if rep.LackingKey != 2 || !slices.Equal(rep.LackedKeys, []string{second}) || rep.Clean() || !rep.AlarmRaised {
			t.Fatalf("rep = %+v; want 2 files lacking %s and an alarm", rep, second)
		}
		if rep.Verified != 2 || rep.PacksVerified != 2 || len(rep.Mismatched)+len(rep.PackMismatched) != 0 {
			t.Fatalf("rep = %+v; want every stored file verified as recorded", rep)
		}
		if n := f.eligible(t); n != 3 {
			t.Fatalf("%d files count as safe, want the 3 whose keys are there", n)
		}

		f.useKeyFile(t, both)
		if n := f.eligible(t); n != 5 {
			t.Fatalf("%d files count as safe with both keys back, want 5", n)
		}
		if rep := f.verify(t); !rep.Clean() || !rep.AlarmCleared {
			t.Fatalf("rep = %+v; want a clean pass that clears the alarm", rep)
		}
		if history, err := f.store.VerifyHistory(context.Background()); err != nil || len(history.Standing) != 0 {
			t.Fatalf("standing = %+v, err = %v; want no failure left", history.Standing, err)
		}
	})
}

// A refused push withdraws the proof of what an encrypted root lacks, and one
// verify gives it back once the file is there again.
func TestRefusedPushToAnEncryptedRootWithdrawsProof(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		path := f.sealedObjectPath(t, lone)
		aside := filepath.Join(t.TempDir(), "aside")
		if err := os.Rename(path, aside); err != nil {
			t.Fatal(err)
		}
		if _, err := f.push(t, Options{}); err == nil {
			t.Fatal("push succeeded")
		}
		if n := f.eligible(t); n != 2 {
			t.Fatalf("%d files count as safe, want the 2 that are still there", n)
		}
		if err := os.Rename(aside, path); err != nil {
			t.Fatal(err)
		}
		f.verify(t)
		if n := f.eligible(t); n != 3 {
			t.Fatalf("%d files count as safe after a verify, want 3", n)
		}
	})
}

// An index older than the destination counts runs from an earlier number, and
// each refused push takes the next one.
func TestPushAtATakenRunNumberSaysToRunAgain(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		first, err := f.push(t, Options{Init: true})
		if err != nil {
			t.Fatal(err)
		}
		f.write(t, "later.txt", "packed, second run\n")
		f.index(t)
		next := first.RunID + 2
		taken := readArtifact(t, f.atDestination(filepath.FromSlash(mapName(first.RunID))))
		if err := os.WriteFile(f.atDestination(filepath.FromSlash(mapName(next))), taken, 0o600); err != nil {
			t.Fatal(err)
		}
		rep, err := f.push(t, Options{})
		if rep.RunID != next {
			t.Fatalf("run %d, want %d", rep.RunID, next)
		}
		requireErrorSaying(t, err, mapName(next), "carries the run number", "run the sync again")
		f.mustPush(t)
	})
}

func TestADamagedSnapshotIsToldAboutOtherSnapshots(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		ctx := context.Background()
		sn := NewSnapshotter(f.store, SnapshotConfig{Dir: t.TempDir(), Keep: 7, Cloud: true, CloudKeep: 7})
		if rep, err := f.push(t, Options{Init: true, Snapshot: sn}); err != nil || rep.SnapshotErr != nil {
			t.Fatalf("push: err=%v snapshot=%v", err, rep.SnapshotErr)
		}
		snaps, err := DiscoverIndexSnapshots(ctx, f.pair.Destination, []string{"pics"})
		if err != nil || len(snaps) != 1 {
			t.Fatalf("snapshots = %+v, %v; want one", snaps, err)
		}
		path := f.atDestination(filepath.FromSlash(snapshotDir(f.names(t), "pics") + "/" + snaps[0].Name))
		stored := readArtifact(t, path)
		stored[len(stored)-1] ^= 0x01
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, stored, 0o600); err != nil {
			t.Fatal(err)
		}
		err = FetchIndexSnapshot(ctx, f.pair.Destination, snaps[0], filepath.Join(t.TempDir(), "index.db"))
		requireErrorSaying(t, err, "index snapshot is damaged", "--snapshot")
	})
}
