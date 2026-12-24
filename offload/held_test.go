package offload

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// heldFixture is one indexed volume whose a.txt the tests offload against the
// target "gone", the destination Unheld leaves out.
type heldFixture struct {
	t    *testing.T
	s    *store.Store
	root string
	vol  store.Volume
}

func newHeldFixture(t *testing.T) *heldFixture {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	indexVolume(t, s, root)
	return &heldFixture{t: t, s: s, root: root, vol: testVolume(t, s)}
}

// write puts content at name, indexes the volume and returns the run.
func (f *heldFixture) write(name, content string) int64 {
	f.t.Helper()
	writeFile(f.t, filepath.Join(f.root, name), content)
	return indexVolume(f.t, f.s, f.root).RunID
}

// cover records a push to target with a vector reaching run.
func (f *heldFixture) cover(target string, run int64) {
	f.t.Helper()
	seedVector(f.t, f.s, f.vol.ID, target, selfNode(f.t, f.s).ID, run)
}

// pull records evidence about a target this node never pushes to.
func (f *heldFixture) pull(target string, run int64) {
	f.t.Helper()
	self := selfNode(f.t, f.s)
	seedVerifiedComponent(f.t, f.s, f.vol.ID, target, self.ID, run)
	seedRelayedFreshness(f.t, f.s, f.vol.ID, target, self.ID, run)
}

func (f *heldFixture) introducedAt(name string) int64 {
	f.t.Helper()
	return rowAt(f.t, f.s, f.vol.ID, name).FirstSeenRunID
}

func (f *heldFixture) offload() {
	f.t.Helper()
	f.cover("gone", indexVolume(f.t, f.s, f.root).RunID)
	rep, err := Offload(context.Background(), f.s, f.root, Options{Name: volName, Paths: []string{"a.txt"}, Require: []string{"gone"}})
	if err != nil {
		f.t.Fatalf("Offload: %v", err)
	}
	oneResult(f.t, rep, "a.txt", OutcomeOffloaded)
}

func (f *heldFixture) unheld(require []string, dests ...string) []string {
	f.t.Helper()
	configured := map[string]*config.Destination{"gone": {Name: "gone", Type: "local"}}
	for _, name := range dests {
		configured[name] = &config.Destination{Name: name, Type: "local"}
	}
	rows, err := Unheld(context.Background(), f.s, UnheldOptions{
		VolumeID: f.vol.ID, Require: require, Destinations: configured, Without: "gone",
	})
	if err != nil {
		f.t.Fatalf("Unheld: %v", err)
	}
	var paths []string
	for _, r := range rows {
		paths = append(paths, r.Path)
	}
	return paths
}

func (f *heldFixture) want(held bool, require []string, dests ...string) {
	f.t.Helper()
	var want []string
	if !held {
		want = []string{"a.txt"}
	}
	if got := f.unheld(require, dests...); !slices.Equal(got, want) {
		f.t.Fatalf("Unheld = %v, want %v", got, want)
	}
}

func TestUnheldPeerThatGotTheFileBeforeTheOffload(t *testing.T) {
	f := newHeldFixture(t)
	f.cover("peer", f.introducedAt("a.txt"))
	f.offload()
	f.want(true, []string{"peer"})
}

func TestUnheldPeerAddedAfterTheOffload(t *testing.T) {
	f := newHeldFixture(t)
	f.offload()
	f.cover("peer", f.write("b.txt", "bravo"))
	f.want(false, []string{"peer"})
}

func TestUnheldPeerPushedOnlyBeforeTheFileAppeared(t *testing.T) {
	f := newHeldFixture(t)
	recordPush(t, f.s, f.vol.ID, "peer")
	f.write("late.txt", "late")
	writeFile(t, filepath.Join(f.root, "a.txt"), "changed")
	run := indexVolume(t, f.s, f.root).RunID
	f.offload()
	f.cover("peer", run)
	f.want(false, []string{"peer"})
}

// A path edited and edited back holds its first content again since the second
// edit; a push in between sent the other content.
func TestUnheldPeerPushedWhileThePathHeldOtherContent(t *testing.T) {
	f := newHeldFixture(t)
	f.cover("peer", f.write("a.txt", "bravo"))
	f.write("a.txt", "alpha")
	f.offload()
	f.want(false, []string{"peer"})
}

func TestUnheldPeerPushedAfterThePathHeldTheContentAgain(t *testing.T) {
	f := newHeldFixture(t)
	f.write("a.txt", "bravo")
	f.cover("peer", f.write("a.txt", "alpha"))
	f.offload()
	f.want(true, []string{"peer"})
}

func TestUnheldRelayedTargetCoveredBeforeTheOffload(t *testing.T) {
	f := newHeldFixture(t)
	f.pull("offsite", f.introducedAt("a.txt"))
	f.offload()
	f.want(true, []string{"offsite"})
}

func TestUnheldRelayedTargetCoveredOnlySinceTheOffload(t *testing.T) {
	f := newHeldFixture(t)
	f.offload()
	f.pull("offsite", f.write("b.txt", "bravo"))
	f.want(false, []string{"offsite"})
}

// A run a peer opened here to push to this node is no push to that peer.
func TestUnheldInboundPeerRunIsNoPush(t *testing.T) {
	f := newHeldFixture(t)
	ctx := context.Background()
	peer, err := f.s.GetOrCreatePeerNode(ctx, "peer", "https://peer.invalid", false)
	if err != nil {
		t.Fatalf("GetOrCreatePeerNode: %v", err)
	}
	id, err := f.s.BeginPeerSyncRun(ctx, f.vol.ID, peer.ID, 1, "peer")
	if err != nil {
		t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	if err := f.s.FinishRun(ctx, id, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	f.offload()
	seedVerifiedComponent(t, f.s, f.vol.ID, "peer", selfNode(t, f.s).ID, f.write("b.txt", "bravo"))
	f.want(false, []string{"peer"})
}

func TestUnheldSameContentStillPresent(t *testing.T) {
	f := newHeldFixture(t)
	f.offload()
	f.want(false, nil)
	f.write("copy.txt", "alpha")
	f.want(true, nil)
}

func TestUnheldOtherDestinationNeedsAVerifiedRecord(t *testing.T) {
	f := newHeldFixture(t)
	f.offload()
	row := rowAt(t, f.s, f.vol.ID, "a.txt")
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "gone", true)
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "unproven", false)
	f.want(false, []string{"gone"}, "unproven")
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "proven", true)
	f.want(true, nil, "unproven", "proven")
}

func TestUnheldLeavesPresentAndMissingRowsOut(t *testing.T) {
	f := newHeldFixture(t)
	if err := os.Remove(filepath.Join(f.root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	indexVolume(t, f.s, f.root)
	f.write("b.txt", "bravo")
	if got := f.unheld(nil); got != nil {
		t.Fatalf("Unheld = %v, want none", got)
	}
}
