package sync

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// deed is what people did with one content at one path, by the number of the step.
type deed struct{ rel, body string }

// remembered is what a person expects of the files that they deleted.
type remembered struct {
	// deletedAt is the last step in which somebody deleted or renamed the file at a
	// path, and writtenAt the first one in which somebody put a content there: the same
	// file, added again where nobody heard of the deletion, is deleted again.
	deletedAt map[string]int
	writtenAt map[deed]int
	// away are the listed files that somebody deleted on a machine and nobody put back
	// anywhere since, or had put on another one that hasn't sent it yet.
	away map[*machine]map[deed]bool
}

func newRemembered() remembered {
	return remembered{deletedAt: map[string]int{}, writtenAt: map[deed]int{}, away: map[*machine]map[deed]bool{}}
}

// puts notes that a person put body at rel on m. What was deleted there before counts as
// replaced: a conflict can bring it back beside the new one.
func (p *play) puts(m *machine, rel, body string) {
	p.appears(rel, body)
	for _, away := range p.away {
		delete(away, deed{rel, body})
	}
	maps.DeleteFunc(p.away[m], func(d deed, _ bool) bool { return d.rel == rel })
}

// appears notes when body was first seen at rel.
func (p *play) appears(rel, body string) {
	if _, known := p.writtenAt[deed{rel, body}]; !known {
		p.writtenAt[deed{rel, body}] = len(p.log)
	}
}

// replaces notes that a person is about to write at rel, where the file can be offloaded.
func (p *play) replaces(t *testing.T, m *machine, rel string) {
	t.Helper()
	body := m.files(t)[rel]
	row, err := m.store.GetByPath(t.Context(), m.volumeID(t), rel)
	freed := err == nil && row.Status == store.StatusOffloaded
	maps.DeleteFunc(p.latest, func(latest string, _ bool) bool {
		return latest == body || freed && blake3Hex(latest) == blake3HexOf(row)
	})
}

// comesBack notes that a deletion of rel can end in both versions, as the damaged one of
// the hub is a later one for a machine that deleted the good one.
func (p *play) comesBack(rel string) {
	for _, away := range p.away {
		maps.DeleteFunc(away, func(d deed, _ bool) bool { return d.rel == rel })
	}
}

// takes notes that a person took the file at rel away from the machine. It can come back
// where the hub's is damaged, see comesBack.
func (p *play) takes(t *testing.T, m *machine, rel, body string) {
	t.Helper()
	p.deletedAt[rel] = len(p.log)
	row, err := m.store.GetByPath(t.Context(), m.volumeID(t), rel)
	if strings.HasPrefix(p.hub.files(t)[rel], "#") {
		return
	}
	if m == p.hub || err != nil || row.Status != store.StatusPresent || blake3Hex(body) != blake3HexOf(row) {
		return
	}
	for _, other := range p.machines[1:] {
		if other != m && other.visible(t)[rel] == body && !p.agreed(t, other, rel, body) {
			return
		}
	}
	if p.away[m] == nil {
		p.away[m] = map[deed]bool{}
	}
	p.away[m][deed{rel, body}] = true
}

func (p *play) someFile(t *testing.T, m *machine) (rel, body string) {
	t.Helper()
	files := m.visible(t)
	if len(files) == 0 {
		return "", ""
	}
	var names []string
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	rel = names[p.random.IntN(len(names))]
	return rel, files[rel]
}

func (p *play) deletes(t *testing.T, m *machine) {
	t.Helper()
	rel, body := p.someFile(t, m)
	if rel == "" {
		return
	}
	p.takes(t, m, rel, body)
	delete(p.latest, body)
	m.remove(t, rel)
	p.note("%s: %s is deleted", p.name(m), rel)
}

func (p *play) renames(t *testing.T, m *machine) {
	t.Helper()
	from, body := p.someFile(t, m)
	to := playedPaths[p.random.IntN(len(playedPaths))]
	if _, err := os.Lstat(m.path(to)); from == "" || err == nil {
		return
	}
	p.takes(t, m, from, body)
	p.replaces(t, m, to)
	if err := os.MkdirAll(filepath.Dir(m.path(to)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(m.path(from), m.path(to)); err != nil {
		t.Fatal(err)
	}
	p.puts(m, to, body)
	p.note("%s: %s is now %s", p.name(m), from, to)
}

// frees offloads one file, which has to leave its content on another machine. The hub
// reads its files first: offload takes its word for those of an unchanged size and time.
func (p *play) frees(t *testing.T, m *machine) {
	t.Helper()
	rel, _ := p.someFile(t, m)
	if m == p.hub || rel == "" || p.scan(t, p.hub, false) != nil {
		return
	}
	before := p.everywhere(t)
	p.note("%s: offload of %s = %s", p.name(m), rel, m.offloads(t, false, rel)[rel])
	p.requireNothingLost(t, before)
}

// losesAnOffload copies the machine's index, offloads files, and puts the copy back: it
// still lists them. That is right after two syncs, which offload needs to free anything.
// A second copy can follow the first one, with a sync between them.
func (p *play) losesAnOffload(t *testing.T, m *machine) {
	t.Helper()
	if m == p.hub {
		return
	}
	delete(p.backups, m)
	for range 2 {
		_ = p.scan(t, m, false)
		p.sync(t, m, 0)
	}
	p.backUp(t, m)
	again := m.backUp(t)
	p.frees(t, m)
	p.frees(t, m)
	if p.random.IntN(2) == 0 {
		p.sync(t, m, 0)
	}
	p.backUp(t, m)
	if p.random.IntN(2) == 0 {
		p.sync(t, m, p.random.IntN(6))
		p.backups[m] = again
		p.backUp(t, m)
	}
}

// offloadsBeforeADeletion lets one machine offload a file which another one then
// deletes, lets the first one hear of it, and has it restore its folder.
func (p *play) offloadsBeforeADeletion(t *testing.T) {
	t.Helper()
	two := p.random.Perm(len(p.machines) - 1)[:2]
	m, other := p.machines[1+two[0]], p.machines[1+two[1]]
	rel, body := p.someFile(t, m)
	if rel == "" {
		return
	}
	for _, one := range []*machine{m, other, m} {
		_ = p.scan(t, one, false)
		p.syncKeeping(t, one)
	}
	if other.visible(t)[rel] != body || m.visible(t)[rel] != body || p.scan(t, p.hub, false) != nil {
		return
	}
	offload := m.offloads(t, false, rel)[rel]
	p.note("%s: offload of %s = %s", p.name(m), rel, offload)
	if offload != "offloaded" {
		return
	}
	p.takes(t, other, rel, body)
	delete(p.latest, body)
	other.remove(t, rel)
	p.note("%s: %s is deleted", p.name(other), rel)
	for _, one := range []*machine{other, m} {
		_ = p.scan(t, one, false)
		p.syncKeeping(t, one)
	}
	gone := deed{rel, body}
	if _, there := p.hub.visible(t)[rel]; !there && p.away[other][gone] && m.lastRun(t, false).Status == store.RunStatusSuccess {
		if p.away[m] == nil {
			p.away[m] = map[deed]bool{}
		}
		p.away[m][gone] = true
		p.note("%s: heard that %s is deleted", p.name(m), rel)
	}
	p.restores(t, m)
}

// restores brings back what the machine offloaded, as a person who wants it here.
func (p *play) restores(t *testing.T, m *machine) {
	t.Helper()
	if m == p.hub {
		return
	}
	p.asksForUnlisted(t, m)
	before := p.everywhere(t)
	had, freed := m.visible(t), m.freed(t)
	rep, err := RestoreFromNode(t.Context(), m.store, m.vol, p.node, RestoreOptions{InPlace: true})
	for gone := range p.away[m] {
		if body, back := m.visible(t)[gone.rel]; freed[gone.rel] && back && body == gone.body {
			t.Fatalf("a restore brought %s of %s back, which was deleted elsewhere:\n%s", gone.rel, p.name(m), p.story())
		}
	}
	for rel, body := range m.visible(t) {
		if had[rel] != body {
			p.puts(m, rel, body)
			delete(p.latest, had[rel])
		}
	}
	p.note("%s: restore = %s, %v", p.name(m), rep.Status, err)
	p.requireNothingLost(t, before)
}

// asksForUnlisted notes that a restore of the whole folder asks for every file which
// the index lists as present, also for one deleted since the last index run. Where the
// hub's copy is damaged, it arrives with a later sync.
func (p *play) asksForUnlisted(t *testing.T, m *machine) {
	t.Helper()
	maps.DeleteFunc(p.away[m], func(gone deed, _ bool) bool {
		row, err := m.store.GetByPath(t.Context(), m.volumeID(t), gone.rel)
		return err == nil && row.Status == store.StatusPresent
	})
}

// requireOnlyDeletedFilesLeft: a file that a sync took off a machine is there under
// another name, gave its name to another version, or was deleted by somebody after that
// version was written.
func (p *play) requireOnlyDeletedFilesLeft(t *testing.T, m *machine, before map[string]string) {
	t.Helper()
	after := m.visible(t)
	var bodies []string
	for _, body := range after {
		bodies = append(bodies, body)
	}
	for rel, body := range before {
		_, stays := after[rel]
		written, known := p.writtenAt[deed{rel, body}]
		if !stays && !slices.Contains(bodies, body) && known && p.deletedAt[rel] < written {
			t.Fatalf("%s of %s is gone, and nobody deleted it:\n%s", rel, p.name(m), p.story())
		}
	}
}

// listedOnHub are the hub's files that its index has. Any other makes way for an
// upload and goes to the history.
func (p *play) listedOnHub(t *testing.T) map[string]string {
	t.Helper()
	files := p.hub.visible(t)
	maps.DeleteFunc(files, func(rel, body string) bool {
		row, err := p.hub.store.GetByPath(t.Context(), p.hub.volumeID(t), rel)
		return err != nil || row.Status != store.StatusPresent || blake3Hex(body) != blake3HexOf(row)
	})
	return files
}

// requireDeletedFilesAway: what somebody deleted on a machine stays away from it.
func (p *play) requireDeletedFilesAway(t *testing.T, m *machine) {
	t.Helper()
	files := m.visible(t)
	for gone := range p.away[m] {
		if body, ok := files[gone.rel]; ok && body == gone.body {
			t.Fatalf("%s of %s is back, and nobody put it back:\n%s", gone.rel, p.name(m), p.story())
		}
	}
}

// requireADeletionAndItsUndoing: once everything is settled, one person deletes a file
// and nobody has it any more. Then another puts it back, one that had it too.
func (p *play) requireADeletionAndItsUndoing(t *testing.T) {
	t.Helper()
	deleter, other := p.machines[1+p.random.IntN(3)], p.machines[1+p.random.IntN(3)]
	rel, body := p.someFile(t, deleter)
	if rel == "" {
		return
	}
	if !p.agreed(t, other, rel, body) {
		other = deleter
	}
	want := p.hub.visible(t)
	p.takes(t, deleter, rel, body)
	delete(p.latest, body)
	deleter.remove(t, rel)
	p.note("%s: in the end, %s is deleted", p.name(deleter), rel)
	delete(want, rel)
	p.requireSettled(t, want)
	other.write(t, rel, body)
	p.puts(other, rel, body)
	p.note("%s: in the end, %s is put back", p.name(other), rel)
	want[rel] = body
	p.requireSettled(t, want)
}
