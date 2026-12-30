package sync

import (
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// peerWord is a laptop that syncs a volume to nas, and a nas that pushes it
// on to offsite. The laptop requires offsite before it offloads a file.
type peerWord struct {
	lap, nas *store.Store
	lapVol   *config.Volume
	nasVol   *config.Volume
	nasNode  *config.Node
	offsite  *config.Destination
	// machines answer the laptop's offload. They hold every file, so that its
	// records alone decide, unless a test serves a real one.
	machines map[string]offload.AskHeld
}

// holdsAll stands for a machine that has every file it is asked about.
func holdsAll(_ context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
	answers := make([]syncproto.HeldAnswer, len(req.Files))
	for i := range answers {
		answers[i].Held = true
	}
	return answers, nil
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
		lap:      openStoreWithName(t, filepath.Join(root, "lap.db"), "lap"),
		nas:      openStoreWithName(t, filepath.Join(root, "nas.db"), "nas"),
		lapVol:   &config.Volume{Name: "pics", Path: lapDir, SyncTo: []string{"nas"}, OffloadRequires: []string{"offsite"}},
		nasVol:   nasVol,
		offsite:  offsite,
		machines: map[string]offload.AskHeld{"nas": holdsAll, "offsite": holdsAll},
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
	return loadOffsiteAs(t, volDir, root, "format = \"encrypted\"\n")
}

func loadOffsiteAs(t *testing.T, volDir, root, layout string) (*config.Volume, *config.Destination) {
	t.Helper()
	body := fmt.Sprintf("[destinations.offsite]\ntype = \"local\"\nroot = %q\n%s"+
		"[volumes.pics]\npath = %q\nsync_to = [\"offsite\"]\n", root, layout, volDir)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestKey(t, cfgPath)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if offsite := cfg.Destinations["offsite"]; offsite.Format == config.FormatEncrypted {
		packsBelow(t, offsite, "1B")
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
	return filepath.Join(dest.Root, ObjectsDirName, testNames().object(decodedHex(blake3Hex(body))))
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

// lapDestinations is the destination table of the laptop's config, which
// declares offsite once the volume syncs there.
func (p *peerWord) lapDestinations() map[string]*config.Destination {
	if !slices.Contains(p.lapVol.SyncTo, "offsite") {
		return nil
	}
	return declared(p.offsite)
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
	rep, err := offload.Offload(context.Background(), p.lap, p.lapVol.Path, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{rel}, Require: p.lapVol.OffloadRequires, RequireDests: p.lapDestinations(), Looks: looking(p.lapDestinations(), p.lapVol.Path),
		Machines: p.machines,
	})
	if err != nil || len(rep.Results) != 1 {
		t.Fatalf("offload %s: results=%+v err=%v", rel, rep.Results, err)
	}
	return rep.Results[0]
}

// requireKept offloads rel and requires it to stay on disk, refused over the
// target the laptop requires, and returns that refusal.
func (p *peerWord) requireKept(t *testing.T, rel string) offload.Failure {
	t.Helper()
	res := p.offload(t, rel)
	if _, err := os.Lstat(filepath.Join(p.lapVol.Path, rel)); err != nil {
		t.Fatalf("offload deleted %s: %v", rel, err)
	}
	if res.Outcome != offload.OutcomeNotDurable || len(res.Failures) != 1 || res.Failures[0].Target != p.lapVol.OffloadRequires[0] {
		t.Fatalf("offload %s = %+v, want a refusal over %s", rel, res, p.lapVol.OffloadRequires[0])
	}
	return res.Failures[0]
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

func (p *peerWord) lapWrites(t *testing.T, rel, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.lapVol.Path, rel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPics(t, p.lap, p.lapVol)
}

func packsIn(t *testing.T, dest *config.Destination) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dest.Root, PacksDirName))
	if err != nil {
		t.Fatal(err)
	}
	packs := map[string]bool{}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), packMapPrefix) {
			packs[e.Name()] = true
		}
	}
	return packs
}

// TestOffloadKeepsOldContentTheHubNoLongerSends: nas's first push dies with
// one pack recorded, the file then changes, offsite is wiped, and the next push
// sends the new content alone.
func TestOffloadKeepsOldContentTheHubNoLongerSends(t *testing.T) {
	p := setupPeerWord(t)
	p.offsite.PackThreshold = 1 << 20
	p.lapAdds(t, "a.txt", "old photo")
	indexPics(t, p.nas, p.nasVol)
	hub := twoVolumes{store: p.nas, dest: p.offsite, vols: map[string]*config.Volume{"pics": p.nasVol}}
	if rep, err := hub.push(t, "pics", dyingAtSecondArtifact); err == nil {
		t.Fatalf("dying push: status=%q, want a failure", rep.Status)
	}
	lost := packsIn(t, p.offsite)
	if len(lost) != 1 {
		t.Fatalf("packs after the dying push: %v, want one", lost)
	}

	p.lapAdds(t, "a.txt", "edited photo")
	if err := os.RemoveAll(p.offsite.Root); err != nil {
		t.Fatal(err)
	}
	p.nasPushes(t)
	for name := range packsIn(t, p.offsite) {
		if lost[name] {
			t.Fatalf("offsite holds pack %s of the old content again", name)
		}
	}
	p.lapPulls(t)
	p.lapWrites(t, "a.txt", "old photo")

	p.requireKept(t, "a.txt")
}

// lapSendsAllBut has the laptop index rel and remove it again before its
// first sync, and puts it back once nas has pushed and reported.
func (p *peerWord) lapSendsAllBut(t *testing.T, rel, body string) {
	t.Helper()
	p.lapWrites(t, rel, body)
	removeAndIndex(t, p.lap, p.lapVol, rel)
	p.lapAdds(t, "other.txt", "another photo")
	p.nasPushes(t)
	p.lapPulls(t)
	p.lapWrites(t, rel, body)
}

// TestOffloadKeepsFileThatWasNeverSent: the pushed run of a later file is
// past the run of a file that no machine but the laptop ever held.
func TestOffloadKeepsFileThatWasNeverSent(t *testing.T) {
	p := setupPeerWord(t)
	p.lapSendsAllBut(t, "a.txt", "unsent photo")
	p.requireNotOffsite(t, "unsent photo")

	p.requireKept(t, "a.txt")
}

// TestOffloadFreesAReturnedFileAfterTheNextPush: the same file, with nas as
// the required target, stays until the laptop's next sync has sent it.
func TestOffloadFreesAReturnedFileAfterTheNextPush(t *testing.T) {
	p := setupPeerWord(t)
	p.lapVol.OffloadRequires = []string{"nas"}
	p.lapSendsAllBut(t, "a.txt", "unsent photo")
	p.requireKept(t, "a.txt")

	p.lapAdds(t, "third.txt", "third photo")
	if res := p.offload(t, "a.txt"); res.Outcome != offload.OutcomeOffloaded {
		t.Fatalf("offload a.txt after the next sync = %+v, want it offloaded", res)
	}
}

// TestOffloadKeepsAnEditTheNodeRefused: the path is frozen on nas, so a sync
// carrying an edit of it ends partial and proves nothing, until the conflict is
// resolved and the next sync has delivered it.
func TestOffloadKeepsAnEditTheNodeRefused(t *testing.T) {
	p := setupPeerWord(t)
	p.lapVol.OffloadRequires = []string{"nas"}
	ctx := context.Background()
	nasCopy := filepath.Join(p.nasVol.Path, "doc.md")
	if err := os.WriteFile(nasCopy, []byte("the nas version"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPics(t, p.nas, p.nasVol)
	p.lapAdds(t, "doc.md", "first edit")
	p.lapWrites(t, "doc.md", "second edit")

	rep, err := SyncNode(ctx, p.lap, p.lapVol, p.nasNode, Options{})
	if err != nil || len(rep.NodeContested) != 1 {
		t.Fatalf("sync of a frozen path: contested=%+v err=%v, want one refusal", rep.NodeContested, err)
	}
	if rep.Status != store.RunStatusPartial {
		t.Errorf("status = %q, want partial", rep.Status)
	}
	p.requireKept(t, "doc.md")
	p.requireEditReaches(t, "new.txt")

	v, err := p.nas.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	if cleared, err := p.nas.ClearContested(ctx, v.ID, "doc.md", "operator"); err != nil || !cleared {
		t.Fatalf("ClearContested = %v, %v", cleared, err)
	}
	p.lapAdds(t, "other.txt", "another photo")
	if res := p.offload(t, "doc.md"); res.Outcome != offload.OutcomeOffloaded {
		t.Fatalf("offload after resolve and sync = %+v, want it offloaded", res)
	}
	if got, err := os.ReadFile(nasCopy); err != nil || string(got) != "second edit" {
		t.Fatalf("nas holds %q, %v; want the second edit", got, err)
	}
}

// requireEditReaches delivers rel while another path is frozen on nas, edits it
// and syncs again. nas heard success for what it took, so the edit replaces it
// without a conflict and only the frozen path is refused.
func (p *peerWord) requireEditReaches(t *testing.T, rel string) {
	t.Helper()
	for _, body := range []string{"delivered", "edited"} {
		p.lapWrites(t, rel, body)
		rep, err := SyncNode(context.Background(), p.lap, p.lapVol, p.nasNode, Options{})
		if err != nil || len(rep.NodeContested) != 1 || len(rep.NodeConflicts) != 0 {
			t.Fatalf("sync of %s %s: contested=%+v conflicts=%+v err=%v, want the frozen path alone", body, rel, rep.NodeContested, rep.NodeConflicts, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(p.nasVol.Path, rel)); err != nil || string(got) != "edited" {
		t.Fatalf("nas holds %q, %v; want the edit", got, err)
	}
}

// TestOffloadKeepsWhatNoPushSends: a push leaves the reserved folders out, so
// offload never frees what lies in them.
func TestOffloadKeepsWhatNoPushSends(t *testing.T) {
	p := setupPeerWord(t)
	p.lapVol.OffloadRequires = []string{"nas"}
	reserved := []string{HistoryDirName, ConflictsDirName, RestoreHistoryDirName, IndexDirName, StagingDirName}
	for _, dir := range reserved {
		if err := os.MkdirAll(filepath.Join(p.lapVol.Path, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.lapVol.Path, dir, "kept.txt"), []byte("under "+dir), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p.lapAdds(t, "sent.txt", "a photo")

	rep, err := offload.Offload(context.Background(), p.lap, p.lapVol.Path, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"."}, Require: p.lapVol.OffloadRequires, Machines: p.machines,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range reserved {
		if _, err := os.Lstat(filepath.Join(p.lapVol.Path, dir, "kept.txt")); err != nil {
			t.Errorf("offload deleted a file no push sends: %v", err)
		}
	}
	if _, err := os.Lstat(filepath.Join(p.lapVol.Path, "sent.txt")); err == nil {
		t.Errorf("sent.txt stayed: %+v", rep.Results)
	}
}

// TestOffloadKeepsWhatAHubHeldUnderALostKey: the hub's encrypted destination
// frees nothing on a machine that only pulled the report of it, whether or not
// the hub has since lost the key.
func TestOffloadKeepsWhatAHubHeldUnderALostKey(t *testing.T) {
	p := setupPeerWord(t)
	_, content := testKeyFile(t, 1)
	p.offsite.KeyFile = filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(p.offsite.KeyFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
	p.lapAdds(t, "a.txt", "first photo")
	p.nasPushes(t)
	p.lapPulls(t)
	if err := os.Remove(p.offsite.KeyFile); err != nil {
		t.Fatal(err)
	}

	p.requireKept(t, "a.txt")
	p.lapPulls(t)
	p.requireKept(t, "a.txt")
}
