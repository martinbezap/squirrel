package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/keys"
)

// Verify counts an object or pack only when a key in the key file opens it.
// What none opens loses its proof, so offload keeps those files, and one
// verify with the key back gives it back.
func TestVerifyWithdrawsTheProofOfWhatNoKeyOpens(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		_, first := f.keyFile(t)
		both, err := keys.AddKey(first, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		f.useKeyFile(t, both)
		f.write(t, "lone-later.txt", strings.Repeat("stored for the second key\n", 8))
		f.write(t, "shared-later.txt", "packed, second key\n")
		f.index(t)
		f.mustPush(t)

		f.useKeyFile(t, first)
		rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
		requireErrorSaying(t, err, "no key in", "opens 2 file(s)", "as they were sent", "until then offload does not rely")
		if strings.Contains(err.Error(), "could not be read") || len(rep.Mismatched)+len(rep.PackMismatched) != 0 {
			t.Fatalf("rep = %+v, err = %v; want the files told apart from damaged ones", rep, err)
		}
		if rep.Verified != 1 || rep.PacksVerified != 1 {
			t.Fatalf("verified %d object(s) and %d pack(s), want the one of each the first key opens", rep.Verified, rep.PacksVerified)
		}
		if n := f.eligible(t); n != 3 {
			t.Fatalf("%d files count as safe, want the 3 the first key opens", n)
		}

		f.useKeyFile(t, both)
		f.verify(t)
		if n := f.eligible(t); n != 5 {
			t.Fatalf("%d files count as safe after a verify with both keys, want 5", n)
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
