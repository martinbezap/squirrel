package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// play is a hub and three machines on which people edit, delete, rename, offload and
// restore the same few files, scan and sync in any order, and lose connections.
type play struct {
	*fleet
	random   *rand.Rand
	machines []*machine
	// written are the contents made so far, and latest those which nobody changed,
	// damaged, deleted or wrote again since: each has to be visible in the end.
	written []string
	latest  map[string]bool
	// backups install an earlier index of a machine again.
	backups map[*machine]func()
	log     []string
	// diskHolds is set once the hub's disk damages no old version any more.
	diskHolds bool
	// programs keep a file of a machine open, and late are the contents which one
	// wrote into a file that a sync had set aside, by the machine.
	programs []program
	late     map[string]*machine
	remembered
}

var playedPaths = []string{"plan.txt", "trips/a.txt", "trips/b.txt", "trips/2026/c.txt"}

func newPlay(t *testing.T, seed uint64) *play {
	f := newFleet(t)
	p := &play{fleet: f, random: rand.New(rand.NewPCG(seed, 76)), machines: []*machine{f.hub}, backups: map[*machine]func(){},
		latest: map[string]bool{}, late: map[string]*machine{}, remembered: newRemembered()}
	for _, name := range []string{"laptop", "desktop", "tablet"} {
		p.machines = append(p.machines, newMachine(t, f, name))
	}
	return p
}

func (p *play) note(format string, args ...any) { p.log = append(p.log, fmt.Sprintf(format, args...)) }

func (p *play) name(m *machine) string {
	return strings.TrimSuffix(filepath.Base(m.store.Path()), ".db")
}

// everywhere is every content that lies on some machine, with one place of each.
func (p *play) everywhere(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, m := range p.machines {
		for rel, body := range m.files(t) {
			out[body] = p.name(m) + ":" + rel
		}
	}
	return out
}

// edit writes a new content, one that was there before, or damages the file.
func (p *play) edit(t *testing.T, m *machine) {
	rel := playedPaths[p.random.IntN(len(playedPaths))]
	what := p.random.IntN(10)
	info, err := os.Stat(m.path(rel))
	p.replaces(t, m, rel)
	switch {
	case what == 0 && err == nil && info.Size() > 0:
		p.damages(t, m, rel, info)
	case what <= 2 && len(p.written) > 0:
		again := p.written[p.random.IntN(len(p.written))]
		m.write(t, rel, again)
		p.puts(m, rel, again)
		delete(p.latest, again)
		p.note("%s: %s is %s again", p.name(m), rel, again)
	default:
		body := fmt.Sprintf("version %d of %s%s", len(p.written)+1, rel, strings.Repeat(".", p.random.IntN(4)))
		p.written = append(p.written, body)
		p.latest[body] = true
		m.write(t, rel, body)
		p.puts(m, rel, body)
		p.note("%s: %s is %s", p.name(m), rel, body)
	}
}

// damages changes the bytes under the same size and time. That is nobody's new version:
// whoever deleted the file deleted this one too.
func (p *play) damages(t *testing.T, m *machine, rel string, info os.FileInfo) {
	t.Helper()
	damaged := strings.Repeat("#", int(info.Size()))
	p.writtenAt[deed{rel, damaged}] = p.writtenAt[deed{rel, m.files(t)[rel]}]
	m.damage(t, rel)
	if m == p.hub {
		p.comesBack(rel)
	}
	p.note("%s: %s is damaged", p.name(m), rel)
}

// damageHistory damages one of the versions which the hub keeps.
func (p *play) damageHistory(t *testing.T) {
	t.Helper()
	var kept []string
	for rel, body := range p.hub.files(t) {
		if isReservedSyncPath(rel) && body != "" {
			kept = append(kept, rel)
		}
	}
	if len(kept) == 0 {
		return
	}
	slices.Sort(kept)
	rel := kept[p.random.IntN(len(kept))]
	p.hub.damage(t, rel)
	if _, below, ok := strings.Cut(strings.TrimPrefix(rel, HistoryDirName+"/"), "/"); ok {
		p.comesBack(below)
	}
	p.note("hub: %s is damaged", rel)
}

// loseConnection drops the machine's calls from the n-th on, that one with or
// without the hub hearing it. Or the hub hears the n-th call, only its answer is
// lost, and the calls after it arrive.
func (p *play) loseConnection(n int) {
	heard, oneAnswer := p.random.IntN(2) == 0, p.random.IntN(3) == 0
	if oneAnswer {
		p.note("only the answer to call %d is lost", n)
	}
	p.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if n--; n > 0 || n < 0 && oneAnswer {
			return false
		}
		if n == 0 && (heard || oneAnswer) {
			p.server.ServeHTTP(httptest.NewRecorder(), r)
		}
		http.Error(w, "connection lost", http.StatusBadGateway)
		return true
	}
}

// sync lets one machine sync, a day after the last one or right after it.
func (p *play) sync(t *testing.T, m *machine, cutAt int) {
	t.Helper()
	m.vol.KeepReplacedFor = config.DefaultKeepReplacedFor
	if p.random.IntN(2) == 0 {
		m.vol.KeepReplacedFor = 0
	}
	p.syncNow(t, m, cutAt)
}

// dayLater syncs when everything that waits is due.
func (p *play) dayLater(t *testing.T, m *machine) {
	t.Helper()
	m.vol.KeepReplacedFor = 0
	p.syncNow(t, m, 0)
}

// syncNow lets one machine sync, and requires that no content is gone afterwards. The
// hub's disk may have damaged an old version just before.
func (p *play) syncNow(t *testing.T, m *machine, cutAt int) {
	t.Helper()
	if !p.diskHolds && p.random.IntN(3) == 0 {
		p.damageHistory(t)
	}
	before, here, onHub := p.everywhere(t), m.visible(t), p.listedOnHub(t)
	if cutAt > 0 {
		p.loseConnection(cutAt)
	}
	rep, err := SyncNode(context.Background(), m.store, m.vol, p.node, Options{})
	p.intercept = nil
	p.note("%s: sync%s", p.name(m), told(rep, err, cutAt))
	for _, c := range rep.NodeConflicts {
		delete(p.away[m], deed{c.KeptAs, m.files(t)[c.KeptAs]})
	}
	for _, there := range []*machine{m, p.hub} {
		for rel, body := range there.visible(t) {
			p.appears(rel, body)
		}
	}
	if strings.Contains(strings.Join(rep.Warnings, " "), "older than their last sync") {
		delete(p.away, m)
	}
	if cutAt > 0 {
		leaveOutReplaced(onHub, m.visible(t))
	}
	p.requireNothingLost(t, before)
	p.requireOnlyDeletedFilesLeft(t, m, here)
	p.requireOnlyDeletedFilesLeft(t, p.hub, onHub)
	p.requireDeletedFilesAway(t, m)
}

// leaveOutReplaced leaves the files out of which the sender has another version. A
// sync that is cut can have moved the hub's to the history before the new one arrived.
func leaveOutReplaced(onHub, sender map[string]string) {
	maps.DeleteFunc(onHub, func(rel, body string) bool {
		now, has := sender[rel]
		return has && now != body
	})
}

// told is what a sync did, without what it didn't.
func told(rep Report, err error, cutAt int) string {
	out := " = " + rep.Status
	if cutAt > 0 {
		out = fmt.Sprintf(" (cut at call %d)%s", cutAt, out)
	}
	if err != nil {
		out += fmt.Sprintf(", %.60s", err)
	}
	for name, paths := range map[string][]string{"took": rep.Fetch.Taken, "replaced": rep.Fetch.Replaced, "removed": rep.Fetch.Removed,
		"behind": rep.NodeBehind, "came back": rep.Fetch.Returned, "deleted": rep.Deletions.Sent, "not deleted": rep.Deletions.Kept, "outdated": rep.Deletions.Outdated} {
		if len(paths) > 0 {
			out += fmt.Sprintf(", %s %q", name, paths)
		}
	}
	for _, c := range rep.NodeConflicts {
		out += fmt.Sprintf(", conflict %q %s", c.Path, c.Why)
	}
	for name, files := range map[string][]FailedFile{"left": rep.Fetch.Left, "failed": rep.Fetch.Failed, "not sent": rep.Transfer.FailedFiles} {
		for _, f := range files {
			out += fmt.Sprintf(", %s %s: %s", name, f.Object, f.Message)
		}
	}
	return out
}

func (p *play) story() string { return strings.Join(p.log, "\n") }

func (p *play) requireNothingLost(t *testing.T, before map[string]string) {
	t.Helper()
	after := p.everywhere(t)
	for body, place := range before {
		if _, stays := after[body]; !stays {
			t.Fatalf("%q was at %s and is gone after:\n%s", body, place, p.story())
		}
	}
}

// scan indexes one machine, unless the session of a lost connection still holds
// the hub's folder.
func (p *play) scan(t *testing.T, m *machine, shallow bool) error {
	t.Helper()
	_, err := index.Index(t.Context(), m.store, m.vol.Path, index.Options{Name: "pics", Shallow: shallow})
	if err != nil && !errors.Is(err, store.ErrVolumeLocked) && !strings.Contains(err.Error(), "the folder is in use") {
		t.Fatal(err)
	}
	p.note("%s: scan, shallow: %v, %v", p.name(m), shallow, err)
	return err
}

// backUp copies the machine's index, or installs the copy it has.
func (p *play) backUp(t *testing.T, m *machine) {
	t.Helper()
	goesBack, has := p.backups[m]
	p.note("%s: backup of the index, installed: %v", p.name(m), has)
	if !has {
		p.backups[m] = m.backUp(t)
		return
	}
	goesBack()
	p.forgetsWhatWasSetAside(m)
	delete(p.backups, m)
	delete(p.away, m)
	if m == p.hub {
		p.serve(t)
		clear(p.away)
	}
}

func (p *play) step(t *testing.T) {
	t.Helper()
	m := p.machines[p.random.IntN(len(p.machines))]
	switch p.random.IntN(40) {
	case 3:
		p.opensAFile(t, m)
		return
	case 4, 5, 6:
		p.writesIntoAnOpenFile(t)
		return
	case 7, 8, 9, 10:
		p.changesAnOpenFile(t)
		return
	case 0, 1:
		p.backUp(t, m)
		return
	case 2:
		p.losesAnOffload(t, m)
		return
	case 11, 12:
		p.offloadsBeforeADeletion(t)
		return
	}
	switch what := p.random.IntN(20); {
	case what < 5:
		p.edit(t, m)
	case what < 7:
		p.deletes(t, m)
	case what < 8:
		p.renames(t, m)
	case what < 9:
		p.frees(t, m)
	case what < 10:
		p.restores(t, m)
	case what < 14:
		_ = p.scan(t, m, p.random.IntN(2) == 0)
	case m == p.hub:
	case what < 18:
		p.sync(t, m, 0)
	default:
		p.sync(t, m, 1+p.random.IntN(12))
	}
}

// settle lets everyone scan and sync until nothing is left to do. The hub's disk is
// good again after two rounds.
func (p *play) settle(t *testing.T) {
	t.Helper()
	p.programs = nil
	for round := range 7 {
		p.diskHolds = p.diskHolds || round == 2
		_ = p.scan(t, p.hub, false)
		for _, m := range p.machines[1:] {
			_ = p.scan(t, m, false)
			p.dayLater(t, m)
		}
	}
}

// requireSettled settles, and requires that everyone then has want, except what they
// offloaded, and what they had and lost before they ever agreed on it with the hub.
func (p *play) requireSettled(t *testing.T, want map[string]string) {
	t.Helper()
	p.settle(t)
	requireEverywhere(t, want, p.hub)
	for _, m := range p.machines[1:] {
		if run := m.lastRun(t, false); run.Status != store.RunStatusSuccess {
			t.Errorf("the last sync of %s ended %s: %s", p.name(m), run.Status, run.Error.String)
		}
		freed, got := m.freed(t), m.visible(t)
		wanted := maps.Clone(want)
		maps.DeleteFunc(wanted, func(rel, body string) bool {
			_, here := got[rel]
			return !here && (freed[rel] || freed[blake3Hex(body)] || p.lostBeforeAgreed(t, m, rel))
		})
		if !maps.Equal(got, wanted) {
			t.Errorf("%s has %q, and not %q", p.name(m), got, wanted)
		}
	}
	seen := slices.Collect(maps.Values(want))
	for body := range p.latest {
		if !slices.Contains(seen, body) {
			t.Errorf("%q is visible nowhere", body)
		}
	}
	if t.Failed() {
		t.Log(p.story())
		t.FailNow()
	}
}

func (p *play) lostBeforeAgreed(t *testing.T, m *machine, rel string) bool {
	t.Helper()
	row, err := m.store.GetByPath(t.Context(), m.volumeID(t), rel)
	return err == nil && row.Status == store.StatusMissing && !p.agreed(t, m, rel, "")
}

// agreed reports whether the machine and the hub agreed on body at rel, or on anything
// where body is empty.
func (p *play) agreed(t *testing.T, m *machine, rel, body string) bool {
	t.Helper()
	hub, err := m.store.GetNodeByName(t.Context(), "hub")
	if store.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	agreed, err := m.store.GetAgreed(t.Context(), store.Peer{NodeID: hub.ID, VolumeID: m.volumeID(t)}, rel)
	if err != nil {
		t.Fatal(err)
	}
	return agreed.Blake3 != nil && (body == "" || !agreed.Deleted && blake3Hex(body) == hex.EncodeToString(agreed.Blake3))
}

// freed has the path and the content of each offloaded file.
func (m *machine) freed(t *testing.T) map[string]bool {
	t.Helper()
	rows, err := m.store.LoadVolumeIndex(t.Context(), m.volumeID(t))
	if err != nil {
		t.Fatal(err)
	}
	freed := map[string]bool{}
	for rel, row := range rows {
		if row.Status == store.StatusOffloaded {
			freed[rel], freed[blake3HexOf(row)] = true, true
		}
	}
	return freed
}

func blake3HexOf(row store.FileRow) string { return hex.EncodeToString(row.Blake3) }

// TestAnythingInAnyOrder plays random edits, damage, also in the hub's history,
// deletions, renames, offloads, restores, older indexes, scans, syncs and lost
// connections. No sync loses a content or removes a file that nobody deleted, no deleted
// file comes back, and in the end all machines hold the same files, among them every
// content nobody changed or deleted.
func TestAnythingInAnyOrder(t *testing.T) {
	for seed := range uint64(playedSeeds) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			p := newPlay(t, seed)
			for range 50 {
				p.step(t)
			}
			p.settle(t)
			p.requireSettled(t, p.hub.visible(t))
			p.requireADeletionAndItsUndoing(t)
		})
	}
}

// TestChangesOnAnArchivesHubInAnyOrder plays changes on the hub's disk, index
// runs, syncs and lost connections. No sync loses a content, and in the end every
// machine has the originals at their names.
func TestChangesOnAnArchivesHubInAnyOrder(t *testing.T) {
	for seed := range uint64(playedSeeds) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			p := newPlay(t, seed)
			p.hub.vol.Mode = archive
			laptops, originals := p.machines[1:], map[string]string{}
			for _, rel := range playedPaths {
				originals[rel] = "original " + rel
				laptops[0].write(t, rel, originals[rel])
			}
			for _, m := range laptops {
				m.syncs(t)
			}
			for n := range 60 {
				p.changesTheHub(t, laptops[p.random.IntN(len(laptops))], n)
			}
			p.requireOriginals(t, originals, laptops)
		})
	}
}

// changesTheHub is one step on the archive: a change on the hub's disk, an index
// run there, or a sync of the laptop m, which may be cut.
func (p *play) changesTheHub(t *testing.T, m *machine, n int) {
	t.Helper()
	switch what := p.random.IntN(10); {
	case what < 3:
		rel := playedPaths[p.random.IntN(len(playedPaths))]
		p.hub.write(t, rel, fmt.Sprintf("change %d of %s", n, rel))
		p.note("hub: %s is changed, %d", rel, n)
	case what < 5:
		_ = p.scan(t, p.hub, false)
	default:
		_ = p.scan(t, m, false)
		cutAt := 0
		if p.random.IntN(2) == 0 {
			cutAt = 1 + p.random.IntN(12)
			p.loseConnection(cutAt)
		}
		before := p.everywhere(t)
		rep, err := SyncNode(context.Background(), m.store, m.vol, p.node, Options{})
		p.intercept = nil
		p.note("%s: sync%s", p.name(m), told(rep, err, cutAt))
		p.requireNothingLost(t, before)
	}
}

func (p *play) requireOriginals(t *testing.T, originals map[string]string, laptops []*machine) {
	t.Helper()
	for range 4 {
		_ = p.scan(t, p.hub, false)
		for _, m := range laptops {
			_ = p.scan(t, m, false)
			p.dayLater(t, m)
		}
	}
	all := p.hub.visible(t)
	for rel, body := range originals {
		if all[rel] != body {
			t.Errorf("%s is %q on the hub", rel, all[rel])
		}
	}
	requireEverywhere(t, all, laptops...)
	for _, m := range laptops {
		if run := m.lastRun(t, false); run.Status != store.RunStatusSuccess {
			t.Errorf("the last sync of %s ended %s: %s", p.name(m), run.Status, run.Error.String)
		}
	}
	if t.Failed() {
		t.Log(p.story())
	}
}

const playedSeeds = 6
