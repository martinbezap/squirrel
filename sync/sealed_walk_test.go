package sync

import (
	"bytes"
	"context"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// After pushes of objects and packs, an index snapshot and a push that died
// while it sent, every file under an encrypted root is an age file, in staging
// perhaps only the beginning of one, every file outside staging opens, and no
// name says what a file holds or whose it is.
func TestEncryptedRootHoldsNothingInTheClear(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		sn := NewSnapshotter(f.store, SnapshotConfig{Dir: t.TempDir(), Keep: 7, Cloud: true, CloudKeep: 7})
		if rep, err := f.push(t, Options{Init: true, Snapshot: sn}); err != nil || rep.SnapshotErr != nil {
			t.Fatalf("push: err=%v snapshot=%v", err, rep.SnapshotErr)
		}
		cut := strings.Repeat("cut off on its way\n", 20)
		f.write(t, "cut.txt", cut)
		f.index(t)
		if rep, err := f.pushCrashing(t, func(c transportCall) bool { return c.op == "put" }, crashMidway); !crashedOn(rep, err) {
			t.Fatalf("crashing push: status=%q err=%v", rep.Status, err)
		}
		cutOff := f.walkEncryptedRoot(t, f.secretNames(t, cut))
		if cutOff == 0 {
			t.Fatal("the dead push left no file in staging")
		}
	})
}

// secretNames is what no name under an encrypted root may show: the volume's
// name, every content hash and every pack key.
func (f *nativeContentFixture) secretNames(t *testing.T, more ...string) []string {
	t.Helper()
	out := []string{"pics"}
	for _, body := range append([]string{lone, shared[0], shared[1]}, more...) {
		out = append(out, blake3Hex(body))
	}
	packs, err := f.store.ListRemotePacks(context.Background(), "vault")
	if err != nil || len(packs) == 0 {
		t.Fatalf("ListRemotePacks = %d, %v; want the pack", len(packs), err)
	}
	for _, p := range packs {
		out = append(out, hex.EncodeToString(p.PackKey))
	}
	return out
}

// walkEncryptedRoot checks every file and directory under the root, and
// returns how many files in staging do not open.
func (f *nativeContentFixture) walkEncryptedRoot(t *testing.T, secrets []string) (cutOff int) {
	t.Helper()
	k, _ := f.keyFile(t)
	err := filepath.WalkDir(f.dst, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == f.dst {
			return err
		}
		rel, err := filepath.Rel(f.dst, p)
		if err != nil {
			return err
		}
		for _, secret := range secrets {
			if strings.Contains(rel, secret) {
				t.Errorf("the name %s shows %s", rel, secret)
			}
		}
		if d.IsDir() {
			return nil
		}
		stored, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		staged := strings.Contains(filepath.ToSlash(rel), "/"+StagingDirName+"/")
		header := []byte(ageHeader)
		begun := staged && bytes.HasPrefix(header, stored)
		if !bytes.HasPrefix(stored, header) && !begun {
			t.Errorf("%s is not an age file", rel)
		}
		if _, err := unsealBytes(k.Identities(), stored); err != nil {
			if !staged {
				t.Errorf("%s does not open: %v", rel, err)
			}
			cutOff++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return cutOff
}
