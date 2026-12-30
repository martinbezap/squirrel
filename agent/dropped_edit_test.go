package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/syncproto"
)

const (
	thirdVersion = "third version, longer again"
	hubEdit      = "edited on the hub"
)

// TestEditAfterADroppedSyncReplaces pins that a file which arrived in a sync the
// laptop never saw finish takes the laptop's next edit as a normal replacement.
func TestEditAfterADroppedSyncReplaces(t *testing.T) {
	for name, interrupt := range map[string]func(*droppedPair, *testing.T, string){
		"a killed laptop":      (*droppedPair).sendAndKill,
		"a dropped connection": (*droppedPair).sendAndDisconnect,
	} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			interrupt(p, t, secondVersion)

			if rep := p.send(t, thirdVersion); len(rep.NodeConflicts)+len(rep.NodeContested) != 0 {
				t.Errorf("the edit = %+v %+v, want no conflict", rep.NodeConflicts, rep.NodeContested)
			}
			p.requireHubHolds(t, thirdVersion)
			p.requireInHistory(t, secondVersion)
		})
	}
}

// TestHubWritesAfterADroppedSyncStayAConflict pins that the laptop's next edit
// does not replace a version the hub wrote itself, indexed or not.
func TestHubWritesAfterADroppedSyncStayAConflict(t *testing.T) {
	cases := map[string]struct {
		write   func(*testing.T, *droppedPair)
		hubKept string
	}{
		"an indexed edit": {func(t *testing.T, p *droppedPair) {
			p.writeOnHub(t, hubEdit)
			p.indexHub(t)
		}, hubEdit},
		"an edit not indexed yet": {func(t *testing.T, p *droppedPair) {
			p.writeOnHub(t, hubEdit)
		}, hubEdit},
		"the delivered version put back after an edit": {func(t *testing.T, p *droppedPair) {
			p.writeOnHub(t, hubEdit)
			p.indexHub(t)
			p.writeOnHub(t, secondVersion)
			p.indexHub(t)
		}, secondVersion},
		"the delivered version put back after a deletion": {func(t *testing.T, p *droppedPair) {
			if err := os.Remove(filepath.Join(p.hubVol.Path, droppedPath)); err != nil {
				t.Fatal(err)
			}
			p.indexHub(t)
			p.writeOnHub(t, secondVersion)
			p.indexHub(t)
		}, secondVersion},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			p.sendAndDisconnect(t, secondVersion)
			tc.write(t, p)

			p.requireConflict(t, p.send(t, thirdVersion), thirdVersion, tc.hubKept)
		})
	}
}

// TestAVersionFromAThirdMachineStaysAConflict pins the same for what another
// machine put at the path, also when it is the very content the laptop had sent.
func TestAVersionFromAThirdMachineStaysAConflict(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.sendAndDisconnect(t, secondVersion)
	if err := os.Remove(filepath.Join(p.hubVol.Path, droppedPath)); err != nil {
		t.Fatal(err)
	}
	p.indexHub(t)
	desktop := p.anotherSender(t, "desktop")
	desktop.send(t, secondVersion)
	p.requireHubHolds(t, secondVersion)

	p.requireConflict(t, p.send(t, thirdVersion), thirdVersion, secondVersion)
}

// TestARestoredLaptopIsBehind pins that a laptop which came back from a backup
// taken before the dropped sync does not bring its old version over the newer
// one.
func TestARestoredLaptopIsBehind(t *testing.T) {
	cases := map[string]struct{ indexRuns int }{
		"with run ids below the dropped sync": {0},
		"with run ids past the dropped sync":  {8},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			backup := p.backUpLaptop(t)
			p.sendAndDisconnect(t, secondVersion)
			p.restoreLaptop(t, backup)
			for range tc.indexRuns {
				p.indexLaptop(t)
			}

			rep, err := p.push()
			if err != nil {
				t.Fatal(err)
			}
			p.requireBehind(t, rep, secondVersion)
		})
	}
}

// TestADamagedHubFileIsNoNewerVersion: other bytes with the size and the time of the
// version they replaced are damage, however the hub came to list them, and the laptop's
// good file takes the name again.
func TestADamagedHubFileIsNoNewerVersion(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	abs := filepath.Join(p.hubVol.Path, droppedPath)
	before, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	damaged := strings.ToUpper(firstVersion)
	p.writeOnHub(t, damaged)
	if err := os.Chtimes(abs, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	p.indexHub(t)

	rep, err := p.push()
	if err != nil {
		t.Fatal(err)
	}
	p.requireConflict(t, rep, firstVersion, damaged)
}

// sendAndKill syncs content and loses the laptop once the file has arrived: the
// hub hears nothing more of this sync.
func (p *droppedPair) sendAndKill(t *testing.T, content string) {
	t.Helper()
	p.edit(t, content)
	p.pushAndKill(t)
}

func (p *droppedPair) pushAndKill(t *testing.T) {
	t.Helper()
	p.dropAfterUpload.Store(true)
	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}
	p.dropAfterUpload.Store(false)
	p.lost.Store(false)
}

// sendAndDisconnect syncs content and loses one call after the file has
// arrived, so the laptop's own report of the failure reaches the hub.
func (p *droppedPair) sendAndDisconnect(t *testing.T, content string) {
	t.Helper()
	p.edit(t, content)
	p.loseVerify.Store(true)
	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}
}

func (p *droppedPair) writeOnHub(t *testing.T, content string) {
	t.Helper()
	abs := filepath.Join(p.hubVol.Path, droppedPath)
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (p *droppedPair) indexHub(t *testing.T) {
	t.Helper()
	indexVolume(t, p.hub, p.hubVol)
}

func (p *droppedPair) indexLaptop(t *testing.T) {
	t.Helper()
	indexVolume(t, p.laptop, p.laptopVol)
}

func indexVolume(t *testing.T, s *store.Store, vol *config.Volume) {
	t.Helper()
	rep, err := index.Index(context.Background(), s, vol.Path, index.Options{Name: vol.Name})
	if err != nil || rep.Errors != 0 {
		t.Fatalf("index = (%+v, %v)", rep, err)
	}
}

// anotherSender is a further machine that syncs the same folder to the hub.
func (p *droppedPair) anotherSender(t *testing.T, name string) *droppedPair {
	t.Helper()
	s := openNamedStore(t, name)
	return &droppedPair{hub: p.hub, hubVol: p.hubVol, node: p.node, laptop: s,
		laptopVol: &config.Volume{Name: p.laptopVol.Name, Path: t.TempDir()}}
}

type laptopBackup struct{ index, file string }

func (p *droppedPair) backUpLaptop(t *testing.T) laptopBackup {
	t.Helper()
	b := laptopBackup{index: filepath.Join(t.TempDir(), "backup.db")}
	if err := p.laptop.Backup(context.Background(), b.index); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(p.laptopVol.Path, droppedPath))
	if err != nil {
		t.Fatal(err)
	}
	b.file = string(content)
	return b
}

func (p *droppedPair) restoreLaptop(t *testing.T, b laptopBackup) {
	t.Helper()
	s, err := store.OpenWithOptions(b.index, store.OpenOptions{NodeName: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	p.laptop = s
	if err := os.WriteFile(filepath.Join(p.laptopVol.Path, droppedPath), []byte(b.file), 0o644); err != nil {
		t.Fatal(err)
	}
	p.indexLaptop(t)
}

func (p *droppedPair) requireConflict(t *testing.T, rep squirrelsync.Report, live, preserved string) {
	t.Helper()
	if len(rep.NodeConflicts) != 1 {
		t.Fatalf("conflicts = %+v, want one", rep.NodeConflicts)
	}
	p.requireHubHolds(t, live)
	at := rep.NodeConflicts[0].PreservedAtPath
	if got, err := os.ReadFile(filepath.Join(p.hubVol.Path, at)); err != nil || string(got) != preserved {
		t.Errorf("the preserved copy at %q = (%q, %v), want %q", at, got, err, preserved)
	}
}

// requireBehind requires that the hub kept its version live over an old copy,
// and that both ends say the sync is incomplete.
func (p *droppedPair) requireBehind(t *testing.T, rep squirrelsync.Report, kept string) {
	t.Helper()
	if !slices.Equal(rep.NodeBehind, []string{droppedPath}) || len(rep.NodeConflicts) != 0 {
		t.Fatalf("behind = %q, conflicts = %+v, want %s behind alone", rep.NodeBehind, rep.NodeConflicts, droppedPath)
	}
	p.requireHubHolds(t, kept)
	if _, err := os.Lstat(filepath.Join(p.hubVol.Path, ConflictsDirName)); !os.IsNotExist(err) {
		t.Errorf("the hub's folder for conflicts: %v, want none", err)
	}
	received := latestReceived(t, p.hub)
	if rep.Status != store.RunStatusPartial || received.Status != store.RunStatusPartial {
		t.Errorf("the laptop's run ended %q and the hub's %q, want both partial", rep.Status, received.Status)
	}
}

func latestReceived(t *testing.T, s *store.Store) store.Run {
	t.Helper()
	runs, err := s.ListRuns(context.Background(), store.ListRunsOpts{Descending: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.PeerNodeID.Valid && r.Kind == store.RunKindSync {
			return r
		}
	}
	t.Fatal("no received sync")
	return store.Run{}
}

// TestOwnUnfinishedDeliveryNeedsItsOrigin pins what the hub asks of an edit
// before it replaces a version delivered by a sync that never finished: the
// sender's later run, and a later version from the machine that introduced the
// delivered one.
func TestOwnUnfinishedDeliveryNeedsItsOrigin(t *testing.T) {
	const arrivedRun, arrivedOrigin = 6, 3
	cases := []struct {
		name       string
		session    int64
		originNode string
		originRun  int64
		want       string
	}{
		{"a later edit", 7, "peerA", arrivedOrigin + 1, syncproto.DispositionSupersede},
		{"no origin", 7, "", 0, syncproto.DispositionConflict},
		{"an origin from another machine", 7, "desktop", arrivedOrigin + 1, syncproto.DispositionConflict},
		{"an older version", 7, "peerA", arrivedOrigin - 1, syncproto.DispositionConflict},
		{"the same introduction", 7, "peerA", arrivedOrigin, syncproto.DispositionConflict},
		{"a sender whose runs are behind", arrivedRun, "peerA", arrivedOrigin + 1, syncproto.DispositionConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newPreStageFixture(t)
			f.seedUnfinishedDelivery(t, ctx, "doc.md", []byte(firstVersion), arrivedRun, arrivedOrigin)
			sess := f.newSession()
			sess.correlatedRunID = tc.session
			entry := planEntry("doc.md", secondVersion)
			entry.OriginNode, entry.OriginRun = tc.originNode, tc.originRun

			plan, err := f.router.planSession(ctx, sess, []syncproto.IndexEntry{entry})
			if err != nil || plan.Dispositions[0].Disposition != tc.want {
				t.Errorf("plan = (%+v, %v), want %s", plan.Dispositions, err, tc.want)
			}
		})
	}
}

// seedUnfinishedDelivery records content at path as delivered by the peer's sync
// run arrivedRun, past the last one that finished, with an origin of the peer's.
func (f *preStageFixture) seedUnfinishedDelivery(t *testing.T, ctx context.Context, path string, content []byte, arrivedRun, originRun int64) {
	t.Helper()
	runID, err := f.store.BeginPeerSyncRun(ctx, f.volID, f.peerID, arrivedRun, "peerA")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.vol.Path, path), content, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := blake3.Sum256(content)
	row := store.FileRow{VolumeID: f.volID, Path: path, Blake3: sum[:], SizeBytes: int64(len(content)),
		MtimeNs: store.NowNs(), Status: store.StatusPresent, FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: store.NowNs()}
	if err := f.store.Upsert(ctx, row, &store.Provenance{NodeID: f.peerID, RunID: originRun}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, runID, store.RunStatusFailed, "the sender left", 1); err != nil {
		t.Fatal(err)
	}
}
