package sync

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// atEveryRead runs do at each look the pass that carries it takes at its context
// while it reads a recorded file.
type atEveryRead struct {
	context.Context
	do func()
}

func (c *atEveryRead) Err() error {
	if calledFrom(".transportChecksums.hash") && calledFrom(".ctxReader.Read") {
		c.do()
	}
	return c.Context.Err()
}

// twoObjects is a destination with two large files and no pack, returned in the
// order a pass reads them.
func twoObjects(t *testing.T) (f *nativeContentFixture, first, second string) {
	t.Helper()
	bodies := []string{"a larger file", "another larger file"}
	f, _ = pushed(t, "8B", map[string]string{"a.txt": bodies[0], "b.txt": bodies[1]})
	slices.SortFunc(bodies, func(a, b string) int {
		if blake3Hex(a) < blake3Hex(b) {
			return -1
		}
		return 1
	})
	return f, bodies[0], bodies[1]
}

// proven reports whether the record of body's object holds a verification.
func (f *nativeContentFixture) proven(t *testing.T, body string) func() bool {
	t.Helper()
	obj, ok := f.remoteObject(t, body)
	if !ok {
		t.Fatalf("no object recorded for %q", body)
	}
	return func() bool {
		now, err := f.store.GetRemoteObject(context.Background(), obj.ContentID, "vault")
		if err != nil {
			t.Error(err)
		}
		return now.VerifiedAtNs.Valid
	}
}

func (f *nativeContentFixture) damageObject(t *testing.T, body string) {
	t.Helper()
	damaged := []byte(body)
	damaged[0] ^= 0xff
	if err := os.WriteFile(f.objectPath(body), damaged, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyWithdrawsABrokenCopyRightAfterItsRead: offload, and a peer that
// pulls the evidence, stop trusting it while the pass still reads the others.
func TestVerifyWithdrawsABrokenCopyRightAfterItsRead(t *testing.T) {
	f, first, _ := twoObjects(t)
	f.damageObject(t, first)
	proven := f.proven(t, first)
	volume := f.volumeID(t)
	var trusted, withdrawn bool
	during := func() {
		if proven() {
			return
		}
		withdrawn = true
		components, err := f.store.ListDestinationRunIDs(context.Background(), volume, "vault")
		if err != nil {
			t.Error(err)
		}
		for _, c := range components {
			trusted = trusted || c.VerifyMethod == store.VerifyMethodFingerprint
		}
	}

	rep, err := VerifyRemote(&atEveryRead{Context: context.Background(), do: during}, f.store, f.pair.Destination)

	if err != nil || len(rep.Mismatched) != 1 {
		t.Fatalf("verify = %+v, %v; want the damaged object", rep, err)
	}
	if !withdrawn {
		t.Error("the broken copy kept its proof while the next file was read")
	}
	if trusted {
		t.Error("the volume's evidence stayed fingerprint-verified beside a lost copy")
	}
}

// TestVerifyNamesMissingFilesBeforeItReads: the listing already says so.
func TestVerifyNamesMissingFilesBeforeItReads(t *testing.T) {
	f, _, second := twoObjects(t)
	proven := f.proven(t, second)
	if err := os.Remove(f.objectPath(second)); err != nil {
		t.Fatal(err)
	}
	var reads, provenAtARead int
	during := func() {
		reads++
		if proven() {
			provenAtARead++
		}
	}

	rep, err := VerifyRemote(&atEveryRead{Context: context.Background(), do: during}, f.store, f.pair.Destination)

	if err != nil || len(rep.Missing) != 1 {
		t.Fatalf("verify = %+v, %v; want the missing object", rep, err)
	}
	if reads == 0 || provenAtARead > 0 {
		t.Errorf("the missing object had its proof at %d of %d reads", provenAtARead, reads)
	}
}

// TestVerifyKeepsWhatItJudgedWhenItEnds: a pass cancelled at the second file
// has recorded the first.
func TestVerifyKeepsWhatItJudgedWhenItEnds(t *testing.T) {
	f, first, second := twoObjects(t)
	f.damageObject(t, first)
	proven, untouched := f.proven(t, first), f.proven(t, second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	during := func() {
		if !proven() {
			cancel()
		}
	}

	_, err := VerifyRemote(&atEveryRead{Context: ctx, do: during}, f.store, f.pair.Destination)

	if err == nil {
		t.Fatal("the cancelled pass succeeded")
	}
	if proven() || !untouched() {
		t.Errorf("proof of the broken copy = %t, of the unread one = %t; want false, true", proven(), untouched())
	}
	f.wantAlarm(t, true)
}

// TestVerifyCallsNothingMissingOnceTheMarkerIsGone: the packs are listed after
// the objects were read, hours later on a big destination.
func TestVerifyCallsNothingMissingOnceTheMarkerIsGone(t *testing.T) {
	f, _ := pushed(t, "8B", map[string]string{"a.txt": "a larger file", "c.txt": "alpha"})
	unmount := func() {
		for _, gone := range []string{filepath.Join(f.dst, "pics", volmark.MarkerName), filepath.Join(f.dst, PacksDirName)} {
			if err := os.RemoveAll(gone); err != nil {
				t.Error(err)
			}
		}
	}

	rep, err := VerifyRemote(&atFirstRead{Context: context.Background(), during: unmount}, f.store, f.pair.Destination)

	if err == nil || len(rep.PacksMissing) != 0 || rep.AlarmRaised {
		t.Errorf("verify = %+v, %v; want the pass ended and nothing called missing", rep, err)
	}
	f.wantAlarm(t, false)
}
