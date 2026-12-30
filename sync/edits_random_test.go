package sync

import (
	"context"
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

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// play is a hub and three machines on which people edit the same few files, scan
// and sync in any order, and lose connections.
type play struct {
	*fleet
	random   *rand.Rand
	machines []*machine
	// written are the contents made so far, and latest those which nobody changed,
	// damaged or wrote again since: each has to be visible in the end.
	written []string
	latest  map[string]bool
	// backups install an earlier index of a machine again.
	backups map[*machine]func()
	log     []string
}

var playedPaths = []string{"plan.txt", "trips/a.txt", "trips/b.txt"}

func newPlay(t *testing.T, seed uint64) *play {
	f := newFleet(t)
	p := &play{fleet: f, random: rand.New(rand.NewPCG(seed, 76)), machines: []*machine{f.hub}, backups: map[*machine]func(){}, latest: map[string]bool{}}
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
	if before, err := os.ReadFile(m.path(rel)); err == nil {
		delete(p.latest, string(before))
	}
	switch {
	case what == 0 && err == nil && info.Size() > 0:
		m.damage(t, rel)
		p.note("%s: %s is damaged", p.name(m), rel)
	case what <= 2 && len(p.written) > 0:
		again := p.written[p.random.IntN(len(p.written))]
		m.write(t, rel, again)
		delete(p.latest, again)
		p.note("%s: %s is %s again", p.name(m), rel, again)
	default:
		body := fmt.Sprintf("version %d of %s%s", len(p.written)+1, rel, strings.Repeat(".", p.random.IntN(4)))
		p.written = append(p.written, body)
		p.latest[body] = true
		m.write(t, rel, body)
		p.note("%s: %s is %s", p.name(m), rel, body)
	}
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
	p.note("hub: %s is damaged", rel)
}

// loseConnection drops the machine's calls from the n-th on, that one with or
// without the hub hearing it.
func (p *play) loseConnection(n int, heard bool) {
	p.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if n--; n > 0 {
			return false
		}
		if n == 0 && heard {
			p.server.ServeHTTP(httptest.NewRecorder(), r)
		}
		http.Error(w, "connection lost", http.StatusBadGateway)
		return true
	}
}

// sync lets one machine sync, and requires that no content is gone afterwards. The
// hub's disk may have damaged an old version just before.
func (p *play) sync(t *testing.T, m *machine, cutAt int) {
	t.Helper()
	if p.random.IntN(3) == 0 {
		p.damageHistory(t)
	}
	before := p.everywhere(t)
	if cutAt > 0 {
		p.loseConnection(cutAt, p.random.IntN(2) == 0)
	}
	rep, err := SyncNode(context.Background(), m.store, m.vol, p.node, Options{})
	p.intercept = nil
	p.note("%s: sync (cut at call %d) = %s, %v, replaced %q, taken %q, behind %q, conflicts %+v, kept %+v, failed %+v", p.name(m), cutAt,
		rep.Status, err, rep.Fetch.Replaced, rep.Fetch.Taken, rep.NodeBehind, rep.NodeConflicts, rep.Fetch.Kept, rep.Transfer.FailedFiles)
	after := p.everywhere(t)
	for body, place := range before {
		if _, stays := after[body]; !stays {
			t.Fatalf("%q was at %s and is gone after:\n%s", body, place, strings.Join(p.log, "\n"))
		}
	}
}

// scan indexes one machine, unless the session of a lost connection still holds
// the hub's folder.
func (p *play) scan(t *testing.T, m *machine, shallow bool) {
	t.Helper()
	_, err := index.Index(t.Context(), m.store, m.vol.Path, index.Options{Name: "pics", Shallow: shallow})
	if err != nil && !errors.Is(err, store.ErrVolumeLocked) && !strings.Contains(err.Error(), "the folder is in use") {
		t.Fatal(err)
	}
	p.note("%s: scan, shallow: %v, %v", p.name(m), shallow, err)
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
	delete(p.backups, m)
	if m == p.hub {
		p.serve(t)
	}
}

func (p *play) step(t *testing.T) {
	t.Helper()
	m := p.machines[p.random.IntN(len(p.machines))]
	if p.random.IntN(20) == 0 {
		p.backUp(t, m)
		return
	}
	switch what := p.random.IntN(10); {
	case what < 4:
		p.edit(t, m)
	case what < 6:
		p.scan(t, m, p.random.IntN(2) == 0)
	case m == p.hub:
	case what < 8:
		p.sync(t, m, 0)
	default:
		p.sync(t, m, 1+p.random.IntN(12))
	}
}

// settle lets everyone scan and sync until nothing is left to do.
func (p *play) settle(t *testing.T) {
	t.Helper()
	for range 5 {
		p.scan(t, p.hub, false)
		for _, m := range p.machines[1:] {
			p.scan(t, m, false)
			p.sync(t, m, 0)
		}
	}
	want := p.hub.visible(t)
	for _, m := range p.machines[1:] {
		if run := m.lastRun(t, false); run.Status != store.RunStatusSuccess {
			t.Errorf("the last sync of %s ended %s: %s", p.name(m), run.Status, run.Error.String)
		}
		if got := m.visible(t); !maps.Equal(got, want) {
			t.Errorf("%s has %q, and the hub %q", p.name(m), got, want)
		}
	}
	seen := slices.Collect(maps.Values(want))
	for body := range p.latest {
		if !slices.Contains(seen, body) {
			t.Errorf("%q is visible nowhere", body)
		}
	}
	if t.Failed() {
		t.Log(strings.Join(p.log, "\n"))
	}
}

// TestEditsInAnyOrder plays random edits, damage, also in the hub's history, scans,
// syncs and lost connections. No sync loses a content, and in the end all machines hold the
// same files, among them every content nobody changed since it was made.
func TestEditsInAnyOrder(t *testing.T) {
	for seed := range uint64(playedSeeds) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			p := newPlay(t, seed)
			for range 40 {
				p.step(t)
			}
			p.settle(t)
		})
	}
}

const playedSeeds = 6
