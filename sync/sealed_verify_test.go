package sync

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

func TestVerifyOfAnUntouchedEncryptedDestinationIsClean(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		rep := f.verify(t)
		if !rep.Clean() || rep.Verified != 1 || rep.PacksVerified != 1 {
			t.Fatalf("rep = %+v, want the object and the pack verified", rep)
		}
	})
}

func TestVerifyReportsADamagedEncryptedArtifact(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		pack, _ := f.onlyPack(t)
		for _, path := range []string{
			f.sealedObjectPath(t, lone),
			f.atDestination(filepath.FromSlash(packName(f.names(t), pack.PackKey))),
		} {
			stored := readArtifact(t, path)
			stored[len(stored)-1] ^= 0x01
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, stored, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
		if err != nil || len(rep.Mismatched) != 1 || len(rep.PackMismatched) != 1 || !rep.AlarmRaised {
			t.Fatalf("rep = %+v, %v; want the object and the pack reported", rep, err)
		}
	})
}

// An sftp server that runs no hash command proves presence and size alone,
// which counts no file as safe to offload.
func TestEncryptedPushToAServerWithoutAHashCommand(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContentNoPrograms, encryptedThreshold).encrypt(t)
	writeEncryptedContent(t, f)
	f.mustInit(t)
	if obj, ok := f.remoteObject(t, lone); !ok || obj.Checksum.Valid {
		t.Fatalf("object record = %+v, want one without a fingerprint", obj)
	}
	if rep := f.verify(t); !rep.Clean() || rep.Verified != 0 || rep.PacksVerified != 0 {
		t.Fatalf("rep = %+v, want nothing verified", rep)
	}
	if n := f.eligible(t); n != 0 {
		t.Fatalf("%d file(s) count as safe", n)
	}
}

func TestEncryptedIndexSnapshotRecovers(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		ctx := context.Background()
		sn := NewSnapshotter(f.store, SnapshotConfig{Dir: t.TempDir(), Keep: 7, Cloud: true, CloudKeep: 7})
		rep, err := f.push(t, Options{Init: true, Snapshot: sn})
		if err != nil || rep.SnapshotErr != nil {
			t.Fatalf("push: err=%v snapshot=%v", err, rep.SnapshotErr)
		}
		snaps, err := DiscoverIndexSnapshots(ctx, f.pair.Destination, []string{"pics"})
		if err != nil || len(snaps) != 1 || snaps[0].RunID != rep.RunID {
			t.Fatalf("snapshots = %+v, %v; want run %d's", snaps, err, rep.RunID)
		}
		name := filepath.FromSlash(snapshotDir(f.names(t), "pics") + "/" + snaps[0].Name)
		if stored := readArtifact(t, filepath.Join(f.dst, name)); !bytes.HasPrefix(stored, []byte(ageHeader)) {
			t.Fatalf("the stored snapshot is not an age file")
		}
		local := filepath.Join(t.TempDir(), "index.db")
		if err := FetchIndexSnapshot(ctx, f.pair.Destination, snaps[0], local); err != nil {
			t.Fatalf("FetchIndexSnapshot: %v", err)
		}
		if _, err := store.PreflightCheckSnapshot(ctx, local); err != nil {
			t.Fatalf("PreflightCheckSnapshot: %v", err)
		}
	})
}

// A kit saved before the newest key was added opens the snapshots written
// until then, and the refusal of a newer one names them.
func TestAnOlderKeyFileIsToldWhichSnapshotsOpen(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		ctx := context.Background()
		sn := NewSnapshotter(f.store, SnapshotConfig{Dir: t.TempDir(), Keep: 7, Cloud: true, CloudKeep: 7})
		push := func(init bool) {
			t.Helper()
			if rep, err := f.push(t, Options{Init: init, Snapshot: sn}); err != nil || rep.SnapshotErr != nil {
				t.Fatalf("push: err=%v snapshot=%v", err, rep.SnapshotErr)
			}
		}
		push(true)
		_, kit := f.keyFile(t)
		grown, err := keys.AddKey(kit, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		f.useKeyFile(t, grown)
		f.write(t, "later.txt", "written after the second key")
		f.index(t)
		push(false)
		f.useKeyFile(t, kit)

		snaps, err := DiscoverIndexSnapshots(ctx, f.pair.Destination, []string{"pics"})
		if err != nil || len(snaps) != 2 {
			t.Fatalf("snapshots = %+v, %v; want two", snaps, err)
		}
		err = FetchIndexSnapshot(ctx, f.pair.Destination, snaps[0], filepath.Join(t.TempDir(), "index.db"))
		if err == nil {
			t.Fatal("the newest snapshot opened with the older key file")
		}
		for _, want := range []string{"does not hold the key", "older than the newest key", "--snapshot", snaps[1].Name} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want it to say %q", err, want)
			}
		}
		if err := FetchIndexSnapshot(ctx, f.pair.Destination, snaps[1], filepath.Join(t.TempDir(), "index.db")); err != nil {
			t.Fatalf("FetchIndexSnapshot of the older one: %v", err)
		}
	})
}
