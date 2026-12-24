package sync

import (
	"context"
	"database/sql"
	"net"
	"os"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
)

func (f *nativeContentFixture) volumeID(t *testing.T) int64 {
	t.Helper()
	v, err := f.store.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	return v.ID
}

// offersHashCommand points the fixture's destination at a server over the
// same root that runs sha256sum.
func (f *nativeContentFixture) offersHashCommand(t *testing.T) {
	t.Helper()
	srv := startSFTPServer(t)
	srv.runsHashCommands(map[string]string{"sha256sum": "sha256"})
	d := f.pair.Destination
	d.Params["host"], d.Params["port"], _ = net.SplitHostPort(srv.addr)
	d.Params["known_hosts_file"] = srv.knownHosts(t, srv.hostKeys[0].PublicKey())
}

// eligible is how many of the volume's files the offload gate would delete
// on the strength of the fixture's destination, under a verify cadence or
// without one.
func (f *nativeContentFixture) eligible(t *testing.T, cadenced bool) int {
	t.Helper()
	res, err := offload.Readiness(context.Background(), f.store, offload.ReadinessOptions{
		VolumeID:       f.volumeID(t),
		Require:        []string{"vault"},
		VerifyCadenced: map[string]bool{"vault": cadenced},
	})
	if err != nil {
		t.Fatalf("offload readiness: %v", err)
	}
	return res.OffloadableFiles
}

// TestVerifyLeavesAPendingFingerprintPending: an artifact that landed on a
// server without a hash command has no fingerprint. When the server offers
// one later, what it reports is compared with nothing squirrel sent, so the
// pass records none and the offload gate keeps refusing the content.
func TestVerifyLeavesAPendingFingerprintPending(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		corrupt    func(t *testing.T, f *nativeContentFixture)
		pending    func(r RemoteVerifyReport) int
	}{
		{
			name: "object", body: "a larger file",
			corrupt: func(t *testing.T, f *nativeContentFixture) {
				if err := os.WriteFile(f.objectPath("a larger file"), []byte("A LARGER FILE"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			pending: func(r RemoteVerifyReport) int { return r.Pending },
		},
		{
			name: "pack", body: "alpha",
			corrupt: func(t *testing.T, f *nativeContentFixture) { f.flipPack(t) },
			pending: func(r RemoteVerifyReport) int { return r.PacksPending },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, sftpContentNoPrograms, config.LayoutPacked)
			f.write(t, "a.txt", tc.body)
			f.index(t)
			f.mustPush(t)
			tc.corrupt(t, f)
			f.offersHashCommand(t)

			rep := f.verify(t)
			for _, cadenced := range []bool{false, true} {
				if n := f.eligible(t, cadenced); n != 0 {
					t.Errorf("offload preview (cadenced=%v) counts %d file(s) as safe, want none", cadenced, n)
				}
			}
			if tc.pending(rep) != 1 || rep.Verified != 0 || rep.PacksVerified != 0 {
				t.Fatalf("rep = %+v, want the %s left pending", rep, tc.name)
			}
			var recorded sql.NullString
			if tc.name == "object" {
				obj, _ := f.remoteObject(t, tc.body)
				recorded = obj.Checksum
			} else {
				packs, err := f.store.ListRemotePacks(context.Background(), "vault")
				if err != nil || len(packs) != 1 {
					t.Fatalf("packs = %+v, %v", packs, err)
				}
				recorded = packs[0].Checksum
			}
			if recorded.Valid {
				t.Fatalf("verify recorded %q for bytes squirrel never sent", recorded.String)
			}
		})
	}
}
