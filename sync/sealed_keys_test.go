package sync

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/keys"
)

// recordedKeys is the keys each record of the vault names, one sorted entry
// per object and pack.
func (f *nativeContentFixture) recordedKeys(t *testing.T) []string {
	t.Helper()
	objects, err := f.store.ListRemoteObjects(context.Background(), "vault")
	if err != nil {
		t.Fatal(err)
	}
	packs, err := f.store.ListRemotePacks(context.Background(), "vault")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, o := range objects {
		out = append(out, "object "+strings.Join(o.KeyFingerprints, ","))
	}
	for _, p := range packs {
		out = append(out, "pack "+strings.Join(p.KeyFingerprints, ","))
	}
	slices.Sort(out)
	return out
}

// addKey adds a key to the fixture's key file and returns its fingerprint.
func (f *nativeContentFixture) addKey(t *testing.T) string {
	t.Helper()
	_, content := f.keyFile(t)
	grown, err := keys.AddKey(content, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.useKeyFile(t, grown)
	k, _ := f.keyFile(t)
	prints := k.Fingerprints()
	return prints[len(prints)-1]
}

func (f *nativeContentFixture) wantRecordedKeys(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := f.recordedKeys(t); !slices.Equal(got, want) {
		t.Fatalf("records name %q, want %q", got, want)
	}
}

// A record of an encrypted destination names the root's first key and the one
// that opens its file: the last key for a file a push sent, and for one it
// found at its name the key that really opened it, an older one included.
func TestEncryptedRecordsNameTheKeysTheirFilesNeed(t *testing.T) {
	for _, b := range append(slices.Clone(contentBackends), sftpContentNoPrograms) {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, encryptedThreshold).encrypt(t)
			k, _ := f.keyFile(t)
			first := k.Fingerprints()[0]
			second := f.addKey(t)
			writeEncryptedContent(t, f)
			f.mustInit(t)
			f.wantRecordedKeys(t, "object "+first+","+second, "pack "+first+","+second)

			third := f.addKey(t)
			if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
				t.Fatal(err)
			}
			f.mustPush(t)
			f.wantRecordedKeys(t, "object "+first+","+second, "pack "+first+","+second)

			f.write(t, "later.txt", strings.Repeat("stored after the third key\n", 8))
			f.index(t)
			f.mustPush(t)
			f.wantRecordedKeys(t, "object "+first+","+second, "object "+first+","+third, "pack "+first+","+second)
		})
	}
}

func TestEncryptedRecordsNameOneKeyOnce(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, encryptedThreshold).encrypt(t)
	k, _ := f.keyFile(t)
	writeEncryptedContent(t, f)
	f.mustInit(t)
	only := k.Fingerprints()[0]
	f.wantRecordedKeys(t, "object "+only, "pack "+only)
}

func TestPlainRecordsNameNoKey(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, encryptedThreshold)
	writeEncryptedContent(t, f)
	f.mustPush(t)
	f.wantRecordedKeys(t, "object ", "pack ")
}

// Two syncs that overlapped around a new key leave one content in two packs.
// Once that key is lost, a restore reads the pack the first key opens.
func TestRestoreReadsThePackThatAHeldKeyOpens(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		_, first := f.keyFile(t)
		db, err := sql.Open("sqlite", f.store.Path())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		exec := func(statement string) {
			t.Helper()
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
		exec("CREATE TABLE set_aside AS SELECT * FROM remote_packs")
		exec("DELETE FROM remote_packs")
		f.addKey(t)
		f.write(t, "later.txt", "packed, second key\n")
		f.index(t)
		f.mustPush(t)
		exec("INSERT INTO remote_packs SELECT * FROM set_aside")

		f.useKeyFile(t, first)
		rep, err := Restore(context.Background(), f.store, f.pair.Volume, f.pair.Destination, RestoreOptions{ToPath: t.TempDir()})
		if failed := rep.Transfer.FailedFiles; err == nil || len(failed) != 1 || failed[0].Object != "later.txt" {
			t.Fatalf("restore: err = %v, failed = %+v; want only later.txt, which needs the lost key", err, failed)
		}
	})
}
