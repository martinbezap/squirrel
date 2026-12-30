package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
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

			if rep := p.send(t, thirdVersion); len(rep.NodeConflicts) != 0 {
				t.Errorf("the edit = %+v, want no conflict", rep.NodeConflicts)
			}
			p.requireHubHolds(t, thirdVersion)
			p.requireInHistory(t, secondVersion)
		})
	}
}

// TestHubEditAfterADroppedSyncIsAConflict: what someone wrote on the hub keeps the
// name, indexed or not, and the laptop's next edit gets a name of its own.
func TestHubEditAfterADroppedSyncIsAConflict(t *testing.T) {
	for name, listed := range map[string]bool{"indexed": true, "not indexed yet": false} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			p.sendAndDisconnect(t, secondVersion)
			p.writeOnHub(t, hubEdit)
			if listed {
				p.indexHub(t)
			}

			p.requireConflict(t, p.sendAgainst(t, thirdVersion), hubEdit, thirdVersion)
		})
	}
}

// TestAnEditReplacesTheContentItWasMadeFrom, whoever put that content on the hub.
func TestAnEditReplacesTheContentItWasMadeFrom(t *testing.T) {
	cases := map[string]func(*testing.T, *droppedPair){
		"put back on the hub after an edit there": func(t *testing.T, p *droppedPair) {
			p.writeOnHub(t, hubEdit)
			p.indexHub(t)
			p.writeOnHub(t, secondVersion)
			p.indexHub(t)
		},
		"sent by another machine after it was gone": func(t *testing.T, p *droppedPair) {
			if err := os.Remove(filepath.Join(p.hubVol.Path, droppedPath)); err != nil {
				t.Fatal(err)
			}
			p.indexHub(t)
			p.anotherSender(t, "desktop").send(t, secondVersion)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			p.sendAndDisconnect(t, secondVersion)
			change(t, p)
			p.requireHubHolds(t, secondVersion)

			p.send(t, thirdVersion)

			p.requireHubHolds(t, thirdVersion)
			p.requireInHistory(t, secondVersion)
		})
	}
}

// TestARestoredLaptopGetsTheLaterVersion: a laptop which came back from a backup
// taken before the dropped sync replaces nothing, and its next sync brings the
// hub's version.
func TestARestoredLaptopGetsTheLaterVersion(t *testing.T) {
	for name, indexRuns := range map[string]int{"with run ids below the dropped sync": 0, "with run ids past the dropped sync": 8} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.send(t, firstVersion)
			backup := p.backUpLaptop(t)
			p.sendAndDisconnect(t, secondVersion)
			p.restoreLaptop(t, backup)
			for range indexRuns {
				p.indexLaptop(t)
			}

			rep, err := p.push()
			if err != nil {
				t.Fatal(err)
			}
			p.requireBehind(t, rep, secondVersion)

			p.pushOK(t)

			p.requireHubHolds(t, secondVersion)
			requireContent(t, filepath.Join(p.laptopVol.Path, droppedPath), secondVersion)
			if _, err := os.Lstat(filepath.Join(p.laptopVol.Path, HistoryDirName)); !os.IsNotExist(err) {
				t.Errorf("the laptop's history: %v, want none for a version the hub has", err)
			}
		})
	}
}

// TestAnOldCopyIsBehindAnEditDuringTheSync: a version which reaches the hub after
// the laptop asked for its files stays, and the next sync brings it.
func TestAnOldCopyIsBehindAnEditDuringTheSync(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.onHub("/v1/sync/begin", func() {
		p.writeOnHub(t, hubEdit)
		p.indexHub(t)
	})

	rep, err := p.push()
	if err != nil {
		t.Fatal(err)
	}
	p.requireBehind(t, rep, hubEdit)

	p.pushOK(t)
	requireContent(t, filepath.Join(p.laptopVol.Path, droppedPath), hubEdit)
}

// TestADamagedHubFileIsNoEdit: other bytes with the size and the time of the
// version they replaced are damage, however the hub came to list them, and the
// laptop's good file takes the name again.
func TestADamagedHubFileIsNoEdit(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	damaged := strings.ToUpper(firstVersion)
	p.damageOnHub(t, damaged)
	p.indexHub(t)

	p.pushOK(t)

	p.requireHubHolds(t, firstVersion)
	p.requireInHistory(t, damaged)
	requireContent(t, filepath.Join(p.laptopVol.Path, droppedPath), firstVersion)
}

// TestDamageNobodyListedStopsNoEdit: the hub finds it as it makes room for the
// laptop's edit, and keeps it as what it is.
func TestDamageNobodyListedStopsNoEdit(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	damaged := strings.ToUpper(firstVersion)
	p.damageOnHub(t, damaged)

	p.send(t, secondVersion)

	p.requireHubHolds(t, secondVersion)
	p.requireInHistory(t, damaged)
}

// damageOnHub changes the hub's file and none of what a quick look sees of it.
func (p *droppedPair) damageOnHub(t *testing.T, content string) {
	t.Helper()
	abs := filepath.Join(p.hubVol.Path, droppedPath)
	before, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	p.writeOnHub(t, content)
	if err := os.Chtimes(abs, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// sendAgainst syncs content which meets another version on the hub.
func (p *droppedPair) sendAgainst(t *testing.T, content string) squirrelsync.Report {
	t.Helper()
	p.edit(t, content)
	rep, err := p.push()
	if err != nil {
		t.Fatal(err)
	}
	return rep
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

// requireConflict requires that the hub kept its version at the path, and that
// both machines have the laptop's under the one name the report gives.
func (p *droppedPair) requireConflict(t *testing.T, rep squirrelsync.Report, hubs, laptops string) {
	t.Helper()
	if len(rep.NodeConflicts) != 1 || rep.Status != store.RunStatusPartial {
		t.Fatalf("sync = %s with conflicts %+v, want partial with one", rep.Status, rep.NodeConflicts)
	}
	c := rep.NodeConflicts[0]
	if c.Path != droppedPath || !c.Renamed || filepath.Dir(c.KeptAs) != filepath.Dir(droppedPath) {
		t.Errorf("conflict = %+v, want %s renamed in its folder", c, droppedPath)
	}
	p.requireHubHolds(t, hubs)
	p.requireSenders(t, c.KeptAs, laptops)
	requireContent(t, filepath.Join(p.laptopVol.Path, c.KeptAs), laptops)
	if _, err := os.Lstat(filepath.Join(p.laptopVol.Path, droppedPath)); !os.IsNotExist(err) {
		t.Errorf("the laptop still has %s (%v)", droppedPath, err)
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
