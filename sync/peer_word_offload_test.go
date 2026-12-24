package sync

import (
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// peerWord is a laptop that syncs a volume to nas, and a nas that pushes it
// on to offsite. The laptop requires offsite before it offloads a file.
type peerWord struct {
	lap, nas *store.Store
	lapVol   *config.Volume
	nasVol   *config.Volume
	nasNode  *config.Node
	offsite  *config.Destination
}

func setupPeerWord(t *testing.T) *peerWord {
	t.Helper()
	root := t.TempDir()
	lapDir, nasDir := filepath.Join(root, "lap"), filepath.Join(root, "nas")
	for _, dir := range []string{lapDir, nasDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	nasVol, offsite := loadOffsite(t, nasDir, filepath.Join(root, "offsite"))
	p := &peerWord{
		lap:     openStoreWithName(t, filepath.Join(root, "lap.db"), "lap"),
		nas:     openStoreWithName(t, filepath.Join(root, "nas.db"), "nas"),
		lapVol:  &config.Volume{Name: "pics", Path: lapDir, SyncTo: []string{"nas"}, OffloadRequires: []string{"offsite"}},
		nasVol:  nasVol,
		offsite: offsite,
	}
	p.nasNode = serveNode(t, "nas", p.nas, &config.Config{
		Volumes:      map[string]*config.Volume{"pics": p.nasVol},
		Destinations: map[string]*config.Destination{"offsite": p.offsite},
		Agent:        &config.Agent{VerifyEvery: time.Hour},
	})
	return p
}

// loadOffsite is one machine's config of the destination named offsite, a
// packed one on the disk at root, and of the volume it pushes there.
func loadOffsite(t *testing.T, volDir, root string) (*config.Volume, *config.Destination) {
	t.Helper()
	body := fmt.Sprintf("[destinations.offsite]\ntype = \"local\"\nroot = %q\nlayout = \"packed\"\npack_threshold = \"1B\"\n"+
		"[volumes.pics]\npath = %q\nsync_to = [\"offsite\"]\n", root, volDir)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg.Volumes["pics"], cfg.Destinations["offsite"]
}

// serveNode serves s's agent under cfg and returns the config another machine
// dials it with.
func serveNode(t *testing.T, name string, s *store.Store, cfg *config.Config) *config.Node {
	t.Helper()
	srv, err := agent.New(agent.Config{
		Listen: "127.0.0.1:0", Token: "test-token", Version: "test", Live: config.NewLive(cfg),
	}, s)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &config.Node{Name: name, Endpoint: endpoint, Token: "test-token"}
}

func indexPics(t *testing.T, s *store.Store, vol *config.Volume) {
	t.Helper()
	if _, err := index.Index(context.Background(), s, vol.Path, index.Options{Name: vol.Name}); err != nil {
		t.Fatalf("index %s: %v", vol.Path, err)
	}
}

// lapAdds writes a file on the laptop and syncs the volume to nas.
func (p *peerWord) lapAdds(t *testing.T, rel, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.lapVol.Path, rel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPics(t, p.lap, p.lapVol)
	rep, err := SyncNode(context.Background(), p.lap, p.lapVol, p.nasNode, Options{})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync to nas: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}
}

func removeAndIndex(t *testing.T, s *store.Store, vol *config.Volume, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(vol.Path, rel)); err != nil {
		t.Fatal(err)
	}
	indexPics(t, s, vol)
}

func pushOffsite(t *testing.T, s *store.Store, vol *config.Volume, dest *config.Destination) {
	t.Helper()
	indexPics(t, s, vol)
	rep, err := RunPair(context.Background(), s, nil, Pair{Volume: vol, Destination: dest}, Options{Init: true})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push to offsite: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}
}

func (p *peerWord) nasPushes(t *testing.T) {
	t.Helper()
	pushOffsite(t, p.nas, p.nasVol, p.offsite)
}

func (p *peerWord) resetAndPush(t *testing.T) {
	t.Helper()
	if _, _, err := p.nas.ResetDestination(context.Background(), "offsite"); err != nil {
		t.Fatalf("reset offsite: %v", err)
	}
	p.nasPushes(t)
}

func (p *peerWord) lapPulls(t *testing.T) {
	t.Helper()
	if _, err := PullDurability(context.Background(), p.lap, p.lapVol, p.nasNode, false); err != nil {
		t.Fatalf("PullDurability: %v", err)
	}
}

func objectIn(dest *config.Destination, body string) string {
	return filepath.Join(dest.Root, ObjectsDirName, blake3Hex(body))
}

func (p *peerWord) requireNotOffsite(t *testing.T, body string) {
	t.Helper()
	if _, err := os.Lstat(objectIn(p.offsite, body)); !os.IsNotExist(err) {
		t.Fatalf("offsite object of %q: %v, want it absent", body, err)
	}
}

func damage(t *testing.T, object string) {
	t.Helper()
	info, err := os.Stat(object)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(object, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(object, make([]byte, info.Size()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func verifyOffsite(t *testing.T, s *store.Store, dest *config.Destination) {
	t.Helper()
	rep, err := VerifyRemote(context.Background(), s, dest)
	if rep.RunID == 0 {
		t.Fatalf("VerifyRemote: no pass recorded, err=%v", err)
	}
	t.Logf("verify offsite: clean=%v err=%v", rep.Clean(), err)
}

func (p *peerWord) offload(t *testing.T, rel string) offload.FileResult {
	t.Helper()
	v, err := p.lap.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	target := p.lapVol.OffloadRequires[0]
	components, err := p.lap.ListDestinationRunIDs(context.Background(), v.ID, target)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range components {
		t.Logf("lap holds for %s: origin=%d run=%d method=%q from_peer=%v", target, c.OriginNodeID, c.OriginRunID, c.VerifyMethod, c.SourceNodeID.Valid)
	}
	rep, err := offload.Offload(context.Background(), p.lap, p.lapVol.Path, offload.Options{
		Name: "pics", Paths: []string{rel}, Require: p.lapVol.OffloadRequires,
	})
	if err != nil || len(rep.Results) != 1 {
		t.Fatalf("offload %s: results=%+v err=%v", rel, rep.Results, err)
	}
	return rep.Results[0]
}

// requireKept offloads rel and requires it to stay on disk, refused over the
// target the laptop requires.
func (p *peerWord) requireKept(t *testing.T, rel string) {
	t.Helper()
	res := p.offload(t, rel)
	if _, err := os.Lstat(filepath.Join(p.lapVol.Path, rel)); err != nil {
		t.Fatalf("offload deleted %s: %v", rel, err)
	}
	if res.Outcome != offload.OutcomeNotDurable || len(res.Failures) != 1 || res.Failures[0].Target != p.lapVol.OffloadRequires[0] {
		t.Fatalf("offload %s = %+v, want a refusal over %s", rel, res, p.lapVol.OffloadRequires[0])
	}
}

// TestOffloadKeepsFileThePeerNeverPushed: nas loses a file before its first
// push, and a later file carries the pushed run past it.
func TestOffloadKeepsFileThePeerNeverPushed(t *testing.T) {
	p := setupPeerWord(t)
	p.lapAdds(t, "old.txt", "old photo")
	p.lapAdds(t, "new.txt", "new photo")
	removeAndIndex(t, p.nas, p.nasVol, "old.txt")
	p.nasPushes(t)
	p.requireNotOffsite(t, "old photo")
	p.lapPulls(t)

	p.requireKept(t, "old.txt")
}

// TestOffloadKeepsFileMissingFromAReplacedDisk: the disk at offsite is
// replaced, and the reset and push on nas cover a lower run than before.
func TestOffloadKeepsFileMissingFromAReplacedDisk(t *testing.T) {
	p := setupPeerWord(t)
	p.lapAdds(t, "a.txt", "first photo")
	p.lapAdds(t, "later.txt", "later photo")
	p.nasPushes(t)
	p.lapPulls(t)

	removeAndIndex(t, p.nas, p.nasVol, "later.txt")
	if err := os.RemoveAll(p.offsite.Root); err != nil {
		t.Fatal(err)
	}
	p.resetAndPush(t)
	p.requireNotOffsite(t, "later photo")
	p.lapPulls(t)

	p.requireKept(t, "later.txt")
}

// TestOffloadKeepsFileWhosePeerCopyWasLostBeforeAReset: the object of a file
// that nas deleted is damaged, and nas follows the repair steps of the
// verification guide.
func TestOffloadKeepsFileWhosePeerCopyWasLostBeforeAReset(t *testing.T) {
	p := setupPeerWord(t)
	p.lapAdds(t, "big.bin", "a big file")
	p.lapAdds(t, "other.txt", "another file")
	p.nasPushes(t)
	p.lapPulls(t)

	removeAndIndex(t, p.nas, p.nasVol, "big.bin")
	damage(t, objectIn(p.offsite, "a big file"))
	verifyOffsite(t, p.nas, p.offsite)
	p.lapPulls(t)
	p.requireKept(t, "big.bin")

	indexPics(t, p.nas, p.nasVol)
	if err := os.Rename(objectIn(p.offsite, "a big file"), filepath.Join(t.TempDir(), "kept")); err != nil {
		t.Fatal(err)
	}
	p.resetAndPush(t)
	verifyOffsite(t, p.nas, p.offsite)
	p.requireNotOffsite(t, "a big file")
	p.lapPulls(t)

	p.requireKept(t, "big.bin")
}

// pullThenPushItself has the laptop pull nas's evidence about offsite and then
// push for the first time to its own disk of that name, at a lower run than
// the evidence covers. It returns the laptop's destination.
func (p *peerWord) pullThenPushItself(t *testing.T) *config.Destination {
	t.Helper()
	p.lapAdds(t, "a.txt", "first photo")
	p.lapAdds(t, "temp.txt", "short-lived")
	p.nasPushes(t)
	p.lapPulls(t)
	removeAndIndex(t, p.lap, p.lapVol, "temp.txt")
	_, own := loadOffsite(t, p.lapVol.Path, filepath.Join(t.TempDir(), "offsite"))
	p.lapVol.SyncTo = append(p.lapVol.SyncTo, "offsite")
	pushOffsite(t, p.lap, p.lapVol, own)
	return own
}

// TestOffloadKeepsFileItsOwnPushLost: the laptop's own verify pass finds the
// object of a file damaged that the laptop pushed itself.
func TestOffloadKeepsFileItsOwnPushLost(t *testing.T) {
	p := setupPeerWord(t)
	own := p.pullThenPushItself(t)
	damage(t, objectIn(own, "first photo"))
	verifyOffsite(t, p.lap, own)

	p.requireKept(t, "a.txt")
}

// TestOwnPushTakesOverPeerEvidence: the laptop's own push replaces what it
// pulled, also at a lower run, and frees a file that it sent.
func TestOwnPushTakesOverPeerEvidence(t *testing.T) {
	p := setupPeerWord(t)
	p.pullThenPushItself(t)

	ctx := context.Background()
	v, err := p.lap.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	self, err := p.lap.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := p.lap.GetDestinationRunID(ctx, v.ID, "offsite", self.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.SourceNodeID.Valid {
		t.Errorf("after the laptop's own push, the component at run %d is still the peer's", c.OriginRunID)
	}

	if res := p.offload(t, "a.txt"); res.Outcome != offload.OutcomeOffloaded {
		t.Fatalf("offload a.txt = %+v, want it offloaded", res)
	}
}
