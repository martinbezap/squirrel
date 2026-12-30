package sync

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// recordUnderMD5 rewrites the fixture's upload record to the md5 of artifact,
// as a version that asked a server for another hash left it.
func (f *nativeContentFixture) recordUnderMD5(t *testing.T, artifact string) {
	t.Helper()
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	sum := md5.Sum(readArtifact(t, artifact))
	for _, table := range []string{"remote_objects", "remote_packs"} {
		if _, err := db.Exec(`UPDATE `+table+` SET checksum_algo = 'md5', checksum = ?`, hex.EncodeToString(sum[:])); err != nil {
			t.Fatalf("record %s under md5: %v", table, err)
		}
	}
}

func (f *nativeContentFixture) offloadAll(t *testing.T) offload.Report {
	t.Helper()
	rep, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"."}, Require: []string{"vault"}, RequireDests: declared(f.pair.Destination), Looks: looking(declared(f.pair.Destination), f.src),
	})
	if err != nil {
		t.Fatalf("offload: %v", err)
	}
	return rep
}

// TestVerifyWithdrawsTheProofOfARetiredChecksum: a record under a checksum
// squirrel no longer computes can't show damage, so a pass withdraws what it
// proves, and offload keeps the file. That is no finding.
func TestVerifyWithdrawsTheProofOfARetiredChecksum(t *testing.T) {
	for _, b := range contentBackends {
		for _, shape := range pendingShapes {
			t.Run(b.name+"/"+shape.name, func(t *testing.T) {
				f := setupNativeContentFixture(t, b, "8B")
				f.write(t, "a.txt", shape.first)
				f.index(t)
				f.mustPush(t)
				artifact := f.artifactOf(t, shape.first)
				f.recordUnderMD5(t, artifact)
				damaged := readArtifact(t, artifact)
				for i := range 4 {
					damaged[i] ^= 0xff
				}
				if err := os.WriteFile(artifact, damaged, 0o644); err != nil {
					t.Fatal(err)
				}

				rep := f.verify(t)
				if !rep.Clean() || rep.Unchecked != 1 || rep.Retired != 1 || !slices.Equal(rep.RetiredAlgos, []string{"md5"}) || rep.AlarmRaised {
					t.Fatalf("rep = %+v, want the artifact unchecked and no finding", rep)
				}
				f.mustPush(t)
				if got := f.offloadAll(t).Offloaded; got != 0 {
					t.Errorf("after a verify and a sync, offload freed %d file(s), want none", got)
				}
				if _, err := os.Stat(filepath.Join(f.src, "a.txt")); err != nil {
					t.Errorf("the file on disk: %v", err)
				}
				demoted := []string{store.VerifyMethodPresenceSize}
				if got := f.newPeer(t, "a.txt").methods(t); !slices.Equal(got, demoted) {
					t.Errorf("a peer holds %v, want %v", got, demoted)
				}

				if err := os.Remove(artifact); err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
					t.Fatal(err)
				}
				f.mustPush(t)
				if got := f.offloadAll(t).Offloaded; got != 1 {
					t.Errorf("after a reset and a sync, offload freed %d file(s), want a.txt", got)
				}
			})
		}
	}
}
