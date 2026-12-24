package sync

import (
	"context"
	"database/sql"
	"maps"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// offersHashCommand points the fixture's destination at a server over the
// same root that runs sha256sum.
func (f *nativeContentFixture) offersHashCommand(t *testing.T) {
	t.Helper()
	srv := startSFTPServer(t)
	srv.runsHashCommands(map[string]string{"sha256sum": "sha256"})
	f.pointsAt(t, srv)
}

// pointsAt moves the fixture's destination to srv, over the same root.
func (f *nativeContentFixture) pointsAt(t *testing.T, srv *sftpTestServer) {
	t.Helper()
	d := f.pair.Destination
	d.Params["host"], d.Params["port"], _ = net.SplitHostPort(srv.addr)
	d.Params["known_hosts_file"] = srv.knownHosts(t, srv.hostKeys[0].PublicKey())
}

// losesHashCommand undoes offersHashCommand: it returns a function that
// points the destination back at the server the fixture has now.
func (f *nativeContentFixture) losesHashCommand() (restore func()) {
	params := maps.Clone(f.pair.Destination.Params)
	return func() { f.pair.Destination.Params = maps.Clone(params) }
}

// eligible is how many of the volume's files the offload gate would delete
// on the strength of the fixture's destination, with every key in its key file
// counted as checked.
func (f *nativeContentFixture) eligible(t *testing.T) int {
	t.Helper()
	res, err := offload.Readiness(context.Background(), f.store, offload.ReadinessOptions{
		VolumeID:     f.volumeID(t),
		Require:      []string{"vault"},
		RequireDests: map[string]*config.Destination{"vault": f.pair.Destination},
		KeyRefusal: func(needed []string) (string, string) {
			k, _ := f.keyFile(t)
			for _, fingerprint := range needed {
				if !slices.Contains(k.Fingerprints(), fingerprint) {
					return "a key is missing", ""
				}
			}
			return "", ""
		},
	})
	if err != nil {
		t.Fatalf("offload readiness: %v", err)
	}
	return res.OffloadableFiles
}

// peerNode is a second node that received files from the fixture's node
// and knows about vault only what it pulls from that node's agent.
type peerNode struct {
	store *store.Store
	vol   *config.Volume
	volID int64
	node  *config.Node
}

func (f *nativeContentFixture) newPeer(t *testing.T, rels ...string) *peerNode {
	t.Helper()
	self, err := f.store.GetSelfNode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := agent.New(agent.Config{
		Listen: "127.0.0.1:0", Token: "test-token", Version: "test",
		Live: config.NewLive(&config.Config{
			Volumes:      map[string]*config.Volume{"pics": f.pair.Volume},
			Destinations: map[string]*config.Destination{"vault": f.pair.Destination},
			Agent:        &config.Agent{VerifyEvery: time.Hour},
		}),
	}, f.store)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}

	p := &peerNode{
		store: openStoreWithName(t, filepath.Join(t.TempDir(), "peer.db"), "laptop"),
		vol:   &config.Volume{Name: "pics", Path: t.TempDir(), OffloadRequires: []string{"vault"}},
		node:  &config.Node{Name: self.Name, Endpoint: endpoint, Token: "test-token"},
	}
	p.volID = f.receive(t, p.store, p.vol, self.Name, rels)
	return p
}

// eligible pulls the fixture node's evidence and returns how many of the
// received files the peer's offload gate would delete on it.
func (p *peerNode) eligible(t *testing.T) int {
	t.Helper()
	ctx := context.Background()
	if _, err := PullDurability(ctx, p.store, p.vol, p.node, false); err != nil {
		t.Fatalf("PullDurability: %v", err)
	}
	res, err := offload.Readiness(ctx, p.store, offload.ReadinessOptions{VolumeID: p.volID, Require: p.vol.OffloadRequires})
	if err != nil {
		t.Fatalf("offload readiness on the peer: %v", err)
	}
	return res.OffloadableFiles
}

// methods lists the verify methods of the components the peer holds.
func (p *peerNode) methods(t *testing.T) []string {
	t.Helper()
	components, err := p.store.ListDestinationRunIDs(context.Background(), p.volID, "vault")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range components {
		out = append(out, c.VerifyMethod)
	}
	return out
}

// receive records the named files on peer as present content that
// originated on the fixture's node.
func (f *nativeContentFixture) receive(t *testing.T, peer *store.Store, vol *config.Volume, from string, rels []string) int64 {
	t.Helper()
	ctx := context.Background()
	v, err := peer.CreateVolume(ctx, vol.Name, vol.Path)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := peer.GetOrCreateOriginNode(ctx, from)
	if err != nil {
		t.Fatal(err)
	}
	run, err := peer.BeginRun(ctx, store.RunKindSync, v.ID, from)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range rels {
		row, err := f.store.GetByPath(ctx, f.volumeID(t), rel)
		if err != nil {
			t.Fatalf("GetByPath %s: %v", rel, err)
		}
		intro, err := f.store.ContentIntroductionRunID(ctx, f.volumeID(t), row.ContentID)
		if err != nil {
			t.Fatal(err)
		}
		row.VolumeID, row.Status, row.FirstSeenRunID, row.LastSeenRunID = v.ID, store.StatusPresent, run, run
		if err := peer.Upsert(ctx, row, &store.Provenance{NodeID: origin.ID, RunID: intro}); err != nil {
			t.Fatal(err)
		}
	}
	return v.ID
}

// pendingShapes are a file that lands as an object of its own and one that
// lands in a pack, under a pack threshold of 8 bytes.
var pendingShapes = []struct{ name, first, second string }{
	{"object", "a larger file", "another larger file"},
	{"pack", "alpha", "bravo"},
}

func (f *nativeContentFixture) remove(t *testing.T, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(f.src, rel)); err != nil {
		t.Fatal(err)
	}
}

// TestFileNeedsItsOwnFingerprint: the vector is fingerprint-verified and
// covers a file's run before the file ever lands. It then lands without a
// fingerprint, and the offload gate refuses it on its own account.
func TestFileNeedsItsOwnFingerprint(t *testing.T) {
	for _, tc := range pendingShapes {
		t.Run(tc.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, sftpContentNoPrograms, "8B")
			loseHashCommand := f.losesHashCommand()
			f.write(t, "a.txt", tc.first)
			f.index(t)
			f.remove(t, "a.txt")
			f.write(t, "b.txt", tc.second)
			f.index(t)
			f.offersHashCommand(t)
			f.mustPush(t)

			loseHashCommand()
			f.write(t, "a.txt", tc.first)
			f.index(t)
			f.mustPush(t)

			if n := f.eligible(t); n != 1 {
				t.Errorf("offload preview counts %d file(s) as safe, want only b.txt", n)
			}
		})
	}
}

// TestAbsentFileWithoutFingerprintKeepsPeersRefusing: a file pushed without
// a fingerprint leaves the volume, and a later push fingerprints the rest.
// Neither that push nor a verify pass upgrades the evidence. This node
// frees the file that has its own fingerprint and keeps the returned one,
// and a peer that pulls the evidence takes neither as safe.
func TestAbsentFileWithoutFingerprintKeepsPeersRefusing(t *testing.T) {
	for _, tc := range pendingShapes {
		t.Run(tc.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, sftpContentNoPrograms, "8B")
			f.write(t, "a.txt", tc.first)
			f.index(t)
			f.mustPush(t)

			f.remove(t, "a.txt")
			f.offersHashCommand(t)
			f.write(t, "b.txt", tc.second)
			f.index(t)
			f.mustPush(t)
			f.verify(t)
			if n := f.newPeer(t, "b.txt").eligible(t); n != 0 {
				t.Errorf("with a.txt absent, the peer's offload preview counts %d file(s) as safe, want none", n)
			}

			f.write(t, "a.txt", tc.first)
			f.index(t)
			f.mustPush(t)

			if n := f.eligible(t); n != 1 {
				t.Errorf("offload preview counts %d file(s) as safe, want only b.txt", n)
			}
			if n := f.newPeer(t, "a.txt", "b.txt").eligible(t); n != 0 {
				t.Errorf("the peer's offload preview counts %d file(s) as safe, want none", n)
			}
		})
	}
}

// TestPendingPushDemotesComponentsItCannotRewrite: the recorded component
// covers a later run than any present file, so the advance of a push cannot
// rewrite it. The push demotes it, and a peer refuses the file that landed
// without a fingerprint.
func TestPendingPushDemotesComponentsItCannotRewrite(t *testing.T) {
	for _, tc := range pendingShapes {
		t.Run(tc.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, sftpContentNoPrograms, "8B")
			loseHashCommand := f.losesHashCommand()
			f.write(t, "a.txt", tc.first)
			f.index(t)
			f.remove(t, "a.txt")
			f.write(t, "b.txt", tc.second)
			f.index(t)
			f.offersHashCommand(t)
			f.mustPush(t)

			loseHashCommand()
			f.remove(t, "b.txt")
			f.write(t, "a.txt", tc.first)
			f.index(t)
			f.mustPush(t)

			if n := f.newPeer(t, "a.txt").eligible(t); n != 0 {
				t.Errorf("the peer's offload preview counts %d file(s) as safe, want none", n)
			}
		})
	}
}

// TestAbsentFingerprintedFileLeavesTheEvidenceAdvancing: a file that left
// the volume with its fingerprint recorded holds nothing back.
func TestAbsentFingerprintedFileLeavesTheEvidenceAdvancing(t *testing.T) {
	for _, tc := range pendingShapes {
		t.Run(tc.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, "8B")
			f.write(t, "a.txt", tc.first)
			f.index(t)
			f.mustPush(t)
			f.remove(t, "a.txt")
			f.write(t, "b.txt", tc.second)
			f.index(t)
			f.mustPush(t)

			if n := f.newPeer(t, "a.txt", "b.txt").eligible(t); n != 2 {
				t.Errorf("the peer's offload preview counts %d file(s) as safe, want both", n)
			}
		})
	}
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
			f := setupNativeContentFixture(t, sftpContentNoPrograms, "8B")
			f.write(t, "a.txt", tc.body)
			f.index(t)
			f.mustPush(t)
			tc.corrupt(t, f)
			f.offersHashCommand(t)

			rep := f.verify(t)
			if n := f.eligible(t); n != 0 {
				t.Errorf("offload preview counts %d file(s) as safe, want none", n)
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
