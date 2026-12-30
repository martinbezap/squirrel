package sync

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// program keeps a file of a machine open for appending, as a logger does.
type program struct {
	machine *machine
	file    *os.File
}

func (p *play) opensAFile(t *testing.T, m *machine) {
	t.Helper()
	if rel, _ := p.someFile(t, m); m != p.hub && rel != "" {
		p.opens(t, m, rel)
	}
}

func (p *play) opens(t *testing.T, m *machine, rel string) {
	t.Helper()
	file, err := os.OpenFile(m.path(rel), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	p.programs = append(p.programs, program{m, file})
	p.note("%s: program %d opens %s", p.name(m), len(p.programs), rel)
}

// changesAnOpenFile lets a program of one machine open a file which another one
// then edits or deletes. Both sync, so the file is set aside under the program's
// hand. The program writes now, or later.
func (p *play) changesAnOpenFile(t *testing.T) {
	t.Helper()
	two := p.random.Perm(len(p.machines) - 1)[:2]
	m, other := p.machines[1+two[0]], p.machines[1+two[1]]
	rel, _ := p.someFile(t, m)
	if rel == "" {
		return
	}
	for _, one := range []*machine{m, other} {
		_ = p.scan(t, one, false)
		p.syncKeeping(t, one)
	}
	body, there := other.visible(t)[rel]
	if !there || m.visible(t)[rel] != body {
		return
	}
	p.opens(t, m, rel)
	if p.random.IntN(2) == 0 {
		p.takes(t, other, rel, body)
		delete(p.latest, body)
		other.remove(t, rel)
		p.note("%s: %s is deleted", p.name(other), rel)
	} else {
		p.replaces(t, other, rel)
		edit := fmt.Sprintf("version %d of %s", len(p.written)+1, rel)
		p.written, p.latest[edit] = append(p.written, edit), true
		other.write(t, rel, edit)
		p.puts(other, rel, edit)
		p.note("%s: %s is %s", p.name(other), rel, edit)
	}
	for _, one := range []*machine{other, m} {
		_ = p.scan(t, one, false)
		p.syncKeeping(t, one)
	}
	if p.random.IntN(3) > 0 {
		p.writes(t, len(p.programs)-1)
	}
}

// syncKeeping syncs right after the last time, so that nothing new is due.
func (p *play) syncKeeping(t *testing.T, m *machine) {
	t.Helper()
	m.vol.KeepReplacedFor = config.DefaultKeepReplacedFor
	p.syncNow(t, m, 0)
}

// whereIs is the path the open file of a program has now, empty once it has none.
func (p *play) whereIs(t *testing.T, open program) string {
	t.Helper()
	held, err := open.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	err = filepath.WalkDir(open.machine.vol.Path, func(abs string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err == nil && os.SameFile(held, info) {
			found, err = filepath.Rel(open.machine.vol.Path, abs)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(found)
}

func (p *play) writesIntoAnOpenFile(t *testing.T) {
	t.Helper()
	if len(p.programs) > 0 {
		p.writes(t, p.random.IntN(len(p.programs)))
	}
}

// writes lets one program add a line. In a file of the folder that is an edit. In
// one that a sync set aside it has to reach the folder again. In one that a restore
// moved away it stays there, and in a file that is gone it is lost, which is what
// keep_replaced_for is the limit of.
func (p *play) writes(t *testing.T, i int) {
	t.Helper()
	open := p.programs[i]
	m, rel := open.machine, p.whereIs(t, open)
	if rel == "" {
		return
	}
	before := m.files(t)[rel]
	line := fmt.Sprintf("\nline %d", len(p.written)+1)
	if !isReservedSyncPath(rel) {
		p.replaces(t, m, rel)
	}
	if _, err := open.file.WriteString(line); err != nil {
		t.Fatal(err)
	}
	body := before + line
	p.written = append(p.written, body)
	delete(p.latest, before)
	switch {
	case store.InHistory(rel):
		p.late[body], p.latest[body] = m, true
	case !isReservedSyncPath(rel):
		p.latest[body] = true
		p.puts(m, rel, body)
	}
	p.note("%s: program %d writes line %d into %s", p.name(m), i+1, len(p.written), rel)
}

// forgetsWhatWasSetAside notes that the machine's index went back: it no longer
// knows what it had set aside since, so nothing brings a late line back, and its
// programs end.
func (p *play) forgetsWhatWasSetAside(m *machine) {
	for body, on := range p.late {
		if on == m {
			delete(p.latest, body)
		}
	}
	p.programs = slices.DeleteFunc(p.programs, func(open program) bool { return open.machine == m })
	maps.DeleteFunc(p.late, func(_ string, on *machine) bool { return on == m })
}
