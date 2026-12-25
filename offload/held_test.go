package offload

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
	// shapes is what a configured destination is, when it isn't a local one.
	shapes map[string]config.Destination
}

func newHeldFixture(t *testing.T) *heldFixture {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	indexVolume(t, s, root)
	return &heldFixture{t: t, s: s, root: root, vol: testVolume(t, s)}
}

// write puts content at name and indexes the volume.
func (f *heldFixture) write(name, content string) {
	f.t.Helper()
	writeFile(f.t, filepath.Join(f.root, name), content)
	indexVolume(f.t, f.s, f.root)
}

// offload frees a.txt, on a gate that checks "gone".
func (f *heldFixture) offload() {
	f.t.Helper()
	seedVector(f.t, f.s, f.vol.ID, "gone", selfNode(f.t, f.s).ID, indexVolume(f.t, f.s, f.root).RunID)
	rep, err := Offload(context.Background(), f.s, f.root, Options{Name: volName, Paths: []string{"a.txt"}, Require: []string{"gone"}, Machines: holdsAll("gone")})
	if err != nil {
		f.t.Fatalf("Offload: %v", err)
	}
	oneResult(f.t, rep, "a.txt", OutcomeOffloaded)
}

func (f *heldFixture) unheld(dests ...string) []string {
	f.t.Helper()
	configured := map[string]*config.Destination{"gone": {Name: "gone", Type: "local"}}
	for _, name := range dests {
		d := f.shapes[name]
		d.Name, d.Type = name, cmp.Or(d.Type, "local")
		configured[name] = &d
	}
	rows, err := Unheld(context.Background(), f.s, UnheldOptions{VolumeID: f.vol.ID, Destinations: configured, Without: "gone"})
	if err != nil {
		f.t.Fatalf("Unheld: %v", err)
	}
	var paths []string
	for _, r := range rows {
		paths = append(paths, r.Path)
	}
	return paths
}

func (f *heldFixture) want(held bool, dests ...string) {
	f.t.Helper()
	var want []string
	if !held {
		want = []string{"a.txt"}
	}
	if got := f.unheld(dests...); !slices.Equal(got, want) {
		f.t.Fatalf("Unheld = %v, want %v", got, want)
	}
}

// A present row counts while the file at its path is the one the index saw.
func TestUnheldSameContentStillPresent(t *testing.T) {
	f := newHeldFixture(t)
	f.offload()
	f.want(false)
	f.write("copy.txt", "alpha")
	f.want(true)

	path := filepath.Join(f.root, "copy.txt")
	indexed := f.mtime("copy.txt")
	f.put("copy.txt", "alpha", indexed.Add(time.Second))
	f.want(false)
	f.put("copy.txt", "alpha, longer", indexed)
	f.want(false)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f.want(false)
	f.put("kept.bin", "alpha", indexed)
	if err := os.Symlink(filepath.Join(f.root, "kept.bin"), path); err != nil {
		t.Fatal(err)
	}
	f.want(false)
}

func TestUnheldMissingAndSupersededRowsHoldNothing(t *testing.T) {
	for name, retire := range map[string]func(*heldFixture){
		"missing": func(f *heldFixture) {
			if err := os.Remove(filepath.Join(f.root, "copy.txt")); err != nil {
				f.t.Fatal(err)
			}
			indexVolume(f.t, f.s, f.root)
		},
		"superseded": func(f *heldFixture) { f.write("copy.txt", "bravo") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newHeldFixture(t)
			f.offload()
			f.write("copy.txt", "alpha")
			indexed := f.mtime("copy.txt")
			retire(f)
			f.put("copy.txt", "alpha", indexed)
			f.want(false)
		})
	}
}

func TestUnheldOtherDestinationNeedsAVerifiedRecord(t *testing.T) {
	f := newHeldFixture(t)
	f.offload()
	row := rowAt(t, f.s, f.vol.ID, "a.txt")
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "gone", true)
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "unproven", false)
	f.want(false, "gone", "unproven")
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "proven", true)
	f.want(true, "unproven", "proven")
}

// The search goes on past a destination whose record keys rule out.
func TestUnheldRecordBehindOneThatKeysRuleOut(t *testing.T) {
	f := newHeldFixture(t)
	f.offload()
	row := rowAt(t, f.s, f.vol.ID, "a.txt")
	sealed := store.RemoteObject{ContentID: row.ContentID, Destination: "keyed", UploadedRunID: row.FirstSeenRunID, KeyFingerprints: []string{"lost"}}
	sealed.ChecksumAlgo, sealed.Checksum, sealed.VerifiedAtNs = landedChecksum(true)
	if err := f.s.InsertRemoteObject(context.Background(), sealed); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "plain", true)
	f.want(false, "keyed")
	f.want(true, "keyed", "plain")
}

// A destination switched to a kind that can gate no offload keeps its old
// records, and offload relies on none of them.
func TestUnheldDestinationThatCanGateNoOffload(t *testing.T) {
	for name, shape := range map[string]config.Destination{
		"kopia":       {Type: "kopia"},
		"sftp mirror": {Type: "sftp", Layout: config.LayoutMirror},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHeldFixture(t)
			f.offload()
			row := rowAt(t, f.s, f.vol.ID, "a.txt")
			insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "switched", true)
			f.want(true, "switched")
			f.shapes = map[string]config.Destination{"switched": shape}
			f.want(false, "switched")
		})
	}
}

func TestUnheldLeavesPresentAndMissingRowsOut(t *testing.T) {
	f := newHeldFixture(t)
	if err := os.Remove(filepath.Join(f.root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	indexVolume(t, f.s, f.root)
	f.write("b.txt", "bravo")
	if got := f.unheld(); got != nil {
		t.Fatalf("Unheld = %v, want none", got)
	}
}

func (f *heldFixture) mtime(name string) time.Time {
	f.t.Helper()
	fi, err := os.Stat(filepath.Join(f.root, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return fi.ModTime()
}

// put writes content at name with that modification time, without indexing.
func (f *heldFixture) put(name, content string, mtime time.Time) {
	f.t.Helper()
	path := filepath.Join(f.root, name)
	writeFile(f.t, path, content)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		f.t.Fatal(err)
	}
}
