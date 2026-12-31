package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// replaceLaptop is a laptop which syncs an archived folder to a hub.
type replaceLaptop struct {
	t            *testing.T
	config, db   string
	folder, hubs string
}

func newReplaceLaptop(t *testing.T, files map[string]string) replaceLaptop {
	t.Helper()
	f := newPullDurabilityFixtureOf(t, pathselect.Mode{Name: pathselect.ModeArchive})
	syncTo(t, f.configPath, "nas")
	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := f.recvStore.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	l := replaceLaptop{t: t, config: f.configPath, db: f.dbPath, folder: cfg.Volumes["pics"].Path, hubs: hub.Path}
	l.write(files)
	l.sync()
	return l
}

// second is another laptop of the same hub, with an empty folder.
func (l replaceLaptop) second() replaceLaptop {
	l.t.Helper()
	root := l.t.TempDir()
	other := replaceLaptop{t: l.t, config: filepath.Join(root, "config.toml"), db: filepath.Join(root, "index.db"), folder: filepath.Join(root, "pics"), hubs: l.hubs}
	text := string(readTestFile(l.t, l.config))
	text = strings.NewReplacer(fmt.Sprintf("%q", l.db), fmt.Sprintf("%q", other.db), fmt.Sprintf("%q", l.folder), fmt.Sprintf("%q", other.folder)).Replace(text)
	writeTestFile(l.t, other.config, "node_name = \"second\"\n"+text)
	if err := os.Mkdir(other.folder, 0o755); err != nil {
		l.t.Fatal(err)
	}
	other.sync()
	return other
}

func (l replaceLaptop) args(args []string) []string {
	return append([]string{"--config", l.config}, args...)
}

func (l replaceLaptop) replace(paths ...string) string {
	l.t.Helper()
	return runCLI(l.t, l.args(append([]string{"replace", "pics"}, paths...))...)
}

func (l replaceLaptop) refused(paths ...string) string {
	l.t.Helper()
	out, err := runCLIExpectErr(l.t, l.args(append([]string{"replace", "pics"}, paths...))...)
	return out + err.Error()
}

func (l replaceLaptop) index() {
	l.t.Helper()
	runCLI(l.t, l.args([]string{"index", "pics"})...)
}

func (l replaceLaptop) sync() {
	l.t.Helper()
	l.index()
	runCLI(l.t, l.args([]string{"sync", "pics", "--to", "nas"})...)
}

func (l replaceLaptop) write(files map[string]string) {
	l.t.Helper()
	for rel, content := range files {
		at := filepath.Join(l.folder, rel)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			l.t.Fatal(err)
		}
		writeTestFile(l.t, at, content)
	}
}

// requireFiles checks the content of each file in root. An empty content stands
// for no file.
func requireFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s in %s holds %q, want %q", rel, root, got, want)
		}
	}
}

func requireHistory(t *testing.T, root, rel, content string) {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(root, ".squirrel-history", "run-*", rel))
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range found {
		if string(readTestFile(t, at)) == content {
			return
		}
	}
	t.Errorf("the history of %s has no %s holding %q among %q", root, rel, content, found)
}

const (
	catEdit = "cat (edited on anna, 29 December).jpg"
	dogEdit = "trip/dog (edited on anna, 29 December).jpg"
)

func TestReplaceOneFileByEitherName(t *testing.T) {
	for _, named := range []string{catEdit, "cat.jpg"} {
		t.Run(named, func(t *testing.T) {
			l := newReplaceLaptop(t, map[string]string{"cat.jpg": "original"})
			l.write(map[string]string{catEdit: "edited"})
			l.sync()

			out := l.replace(named)

			requireSays(t, out, catEdit+" takes the place of cat.jpg")
			for _, root := range []string{l.folder, l.hubs} {
				requireFiles(t, root, map[string]string{"cat.jpg": "edited", catEdit: ""})
				requireHistory(t, root, "cat.jpg", "original")
			}
			requireReplaceRun(t, l.db, store.RunStatusSuccess)
		})
	}
}

// requireReplaceRun checks the newest audit run and its entry.
func requireReplaceRun(t *testing.T, db, status string) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runs, err := s.ListRuns(ctx, store.ListRunsOpts{Descending: true})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(runs, func(run store.Run) bool { return run.Kind == store.RunKindAudit })
	if i < 0 {
		t.Fatalf("no audit run among %v", runs)
	}
	if runs[i].Status != status {
		t.Errorf("replace run is %s, want %s", runs[i].Status, status)
	}
	entries, err := s.ListRunAudit(ctx, runs[i].ID)
	if err != nil || len(entries) == 0 || entries[0].Transition != store.TransitionDelete {
		t.Errorf("audit entries = %+v, %v", entries, err)
	}
}

func TestReplaceListsMoreThanOneFile(t *testing.T) {
	l := newReplaceLaptop(t, map[string]string{"cat.jpg": "original cat", "trip/dog.jpg": "original dog"})
	l.write(map[string]string{catEdit: "edited cat", dogEdit: "edited dog"})
	l.sync()

	out := l.replace(catEdit, dogEdit)

	requireSays(t, out, catEdit+" would take the place of cat.jpg", dogEdit+" would take the place of trip/dog.jpg",
		"Each file is checked right before it is replaced", "--yes")
	requireFiles(t, l.folder, map[string]string{"cat.jpg": "original cat", catEdit: "edited cat", "trip/dog.jpg": "original dog"})

	l.replace(catEdit, dogEdit, "--yes")

	for _, root := range []string{l.folder, l.hubs} {
		requireFiles(t, root, map[string]string{"cat.jpg": "edited cat", catEdit: "", "trip/dog.jpg": "edited dog", dogEdit: ""})
		requireHistory(t, root, "cat.jpg", "original cat")
		requireHistory(t, root, "trip/dog.jpg", "original dog")
	}
}

func TestReplaceAFolder(t *testing.T) {
	const first, other = "trip/cow (edited on anna, 29 December).jpg", "trip/cow (edited on ben, 29 December).jpg"
	l := newReplaceLaptop(t, map[string]string{"cat.jpg": "original cat", "trip/dog.jpg": "original dog", "trip/cow.jpg": "original cow", "trip/fox.jpg": "fox"})
	l.write(map[string]string{catEdit: "edited cat", dogEdit: "edited dog", first: "cow one", other: "cow two"})
	l.sync()

	out := l.refused("trip")
	requireSays(t, out, "left  trip/cow.jpg: 2 edited versions lie beside it, name the version you want: "+first+", "+other,
		dogEdit+" would take the place of trip/dog.jpg", "--yes")
	requireFiles(t, l.folder, map[string]string{"trip/dog.jpg": "original dog"})

	out = l.refused("trip", "--yes")
	requireSays(t, out, dogEdit+" takes the place of trip/dog.jpg", "1 of the named files or paths were not replaced")
	requireFiles(t, l.hubs, map[string]string{"trip/dog.jpg": "edited dog", "trip/cow.jpg": "original cow", first: "cow one", other: "cow two", "cat.jpg": "original cat"})

	l.replace(other)
	requireFiles(t, l.hubs, map[string]string{"trip/cow.jpg": "cow two", first: "cow one", other: ""})
}

// TestReplaceRefusesAVersionWithTheSameSizeAndTime, which a sync would take for
// damage, until the time of the edited one differs.
func TestReplaceRefusesAVersionWithTheSameSizeAndTime(t *testing.T) {
	l := newReplaceLaptop(t, map[string]string{"cat.jpg": "original"})
	original, err := os.Stat(filepath.Join(l.folder, "cat.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	edited := filepath.Join(l.folder, catEdit)
	l.write(map[string]string{catEdit: "ORIGINAL"})
	if err := os.Chtimes(edited, original.ModTime(), original.ModTime()); err != nil {
		t.Fatal(err)
	}
	l.sync()

	requireSays(t, l.refused(catEdit), "takes for damage and not for an edit", "`touch`", "`squirrel index pics`")
	requireFiles(t, l.folder, map[string]string{"cat.jpg": "original", catEdit: "ORIGINAL"})

	later := original.ModTime().Add(time.Second)
	if err := os.Chtimes(edited, later, later); err != nil {
		t.Fatal(err)
	}
	l.index()
	l.replace(catEdit)

	requireFiles(t, l.hubs, map[string]string{"cat.jpg": "ORIGINAL", catEdit: ""})
}

// replaceRefusal is a state of a laptop in which `replace` changes nothing.
type replaceRefusal struct {
	name    string
	prepare func(l replaceLaptop)
	named   string
	why     string
}

func replaceRefusals() []replaceRefusal {
	remove := func(l replaceLaptop, rel string) {
		if err := os.Remove(filepath.Join(l.folder, rel)); err != nil {
			l.t.Fatal(err)
		}
	}
	return []replaceRefusal{
		{name: "no edited version", named: "trip/fox.jpg", why: "trip/fox.jpg: no edited version to put there"},
		{name: "no original", named: "owl (edited on anna, 29 December).jpg", why: "there is no owl.jpg to replace",
			prepare: func(l replaceLaptop) {
				l.write(map[string]string{"owl (edited on anna, 29 December).jpg": "owl"})
				l.sync()
			}},
		{name: "edited version changed", why: "it has changed or gone since the last index run",
			prepare: func(l replaceLaptop) { l.write(map[string]string{catEdit: "edited again"}) }},
		{name: "original changed", why: "cat.jpg: it has changed here since the last index run",
			prepare: func(l replaceLaptop) { l.write(map[string]string{"cat.jpg": "saved over"}) }},
		{name: "original not sent yet", why: "cat.jpg has not reached nas as it is here: run `squirrel sync pics` first",
			prepare: func(l replaceLaptop) { l.write(map[string]string{"cat.jpg": "saved over"}); l.index() }},
		{name: "original missing", why: "cat.jpg is missing here",
			prepare: func(l replaceLaptop) { remove(l, "cat.jpg"); l.index() }},
		{name: "original offloaded", why: "cat.jpg is offloaded here",
			prepare: func(l replaceLaptop) { offloadByHand(l, "cat.jpg") }},
		{name: "edited version offloaded", why: "it is offloaded here",
			prepare: func(l replaceLaptop) { offloadByHand(l, catEdit) }},
		{name: "original is a database in use", why: "cat.jpg-wal holds writes",
			prepare: func(l replaceLaptop) { l.write(map[string]string{"cat.jpg-wal": "writes"}) }},
		{name: "edited version is a database in use", why: catEdit + "-wal holds writes",
			prepare: func(l replaceLaptop) { l.write(map[string]string{catEdit + "-wal": "writes"}) }},
		{name: "another run", why: "is already running", prepare: beginRunByHand},
	}
}

func TestReplaceRefusals(t *testing.T) {
	for _, tc := range replaceRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			l := newReplaceLaptop(t, map[string]string{"cat.jpg": "original", "trip/fox.jpg": "fox"})
			l.write(map[string]string{catEdit: "edited"})
			l.sync()
			if tc.prepare != nil {
				tc.prepare(l)
			}
			named := tc.named
			if named == "" {
				named = catEdit
			}
			before := folderContents(t, l.folder)

			requireSays(t, l.refused(named), tc.why)

			if after := folderContents(t, l.folder); after != before {
				t.Errorf("a refused replace changed the folder from %s to %s", before, after)
			}
		})
	}
}

// folderContents names every file in root, the history included, with its content.
func folderContents(t *testing.T, root string) string {
	t.Helper()
	var out strings.Builder
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		fmt.Fprintf(&out, "%q=%q ", strings.TrimPrefix(path, root), readTestFile(t, path))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// offloadByHand marks the file offloaded and removes it, as `offload` leaves it.
func offloadByHand(l replaceLaptop, rel string) {
	l.t.Helper()
	ctx := context.Background()
	s, volume := openLaptopStore(l)
	defer s.Close()
	row, err := s.GetByPath(ctx, volume.ID, rel)
	if err != nil {
		l.t.Fatal(err)
	}
	runID, _, err := s.BeginOffloadRunIfClear(ctx, volume.ID)
	if err != nil {
		l.t.Fatal(err)
	}
	if err := s.MarkOffloaded(ctx, volume.ID, rel, row.ContentID, runID); err != nil {
		l.t.Fatal(err)
	}
	if err := s.FinishRun(ctx, runID, store.RunStatusSuccess, "", 1); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(l.folder, rel)); err != nil {
		l.t.Fatal(err)
	}
}

func beginRunByHand(l replaceLaptop) {
	l.t.Helper()
	s, volume := openLaptopStore(l)
	l.t.Cleanup(func() { _ = s.Close() })
	if _, _, err := s.BeginDeleteRunIfClear(context.Background(), volume.ID); err != nil {
		l.t.Fatal(err)
	}
}

func openLaptopStore(l replaceLaptop) (*store.Store, store.Volume) {
	l.t.Helper()
	s, err := store.Open(l.db)
	if err != nil {
		l.t.Fatal(err)
	}
	volume, err := s.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		l.t.Fatal(err)
	}
	return s, volume
}

func TestReplaceRefusesAMachineWithoutAHub(t *testing.T) {
	f := newPullDurabilityFixtureOf(t, pathselect.Mode{Name: pathselect.ModeArchive})
	runCLI(t, "--config", f.configPath, "index", "pics")

	_, err := runCLIExpectErr(t, "--config", f.configPath, "replace", "pics", "a.txt")

	if want := "run it on a laptop"; !strings.Contains(err.Error(), want) {
		t.Errorf("replace = %v, want %q", err, want)
	}
}

func TestReplaceAfterAnotherLaptopReplacedTheSameFile(t *testing.T) {
	const own = "cat (edited on second, 29 December).jpg"
	first := newReplaceLaptop(t, map[string]string{"cat.jpg": "original"})
	second := first.second()
	first.write(map[string]string{catEdit: "from the first"})
	first.sync()
	second.write(map[string]string{own: "from the second"})
	second.sync()
	first.replace(catEdit)

	out := second.refused(own)

	requireSays(t, out, "Where another version had reached the hub first, yours is beside it again")
	requireFiles(t, first.hubs, map[string]string{"cat.jpg": "from the first"})
	requireFiles(t, second.folder, map[string]string{"cat.jpg": "from the first"})
	requireHistory(t, second.folder, "cat.jpg", "original")
	beside, err := filepath.Glob(filepath.Join(first.hubs, "cat (edited on second, *).jpg"))
	if err != nil || len(beside) != 1 || string(readTestFile(t, beside[0])) != "from the second" {
		t.Errorf("the hub keeps %q beside, %v", beside, err)
	}
}
