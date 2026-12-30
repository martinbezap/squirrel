package main

import (
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// laptopAndHub is a laptop which syncs the folder pics to its hub, and the
// hub's agent.
type laptopAndHub struct {
	t                      *testing.T
	root                   string
	lapCfg, lapDB, pics    string
	hubCfg, hubDB, hubPics string
	endpoint               string
	// intercept, when set, sees each request to the hub first and reports
	// whether it has answered it.
	intercept atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
}

func newLaptopAndHub(t *testing.T) *laptopAndHub {
	t.Helper()
	root := t.TempDir()
	m := &laptopAndHub{t: t, root: root,
		lapDB: filepath.Join(root, "lap", "index.db"), pics: filepath.Join(root, "lap", "pics"),
		hubDB: filepath.Join(root, "hub.db"), hubPics: filepath.Join(root, "hub-pics"),
	}
	for _, dir := range []string{m.pics, m.hubPics} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.hubCfg = writeCheckConfig(t, fmt.Sprintf("node_name = \"hub\"\ndb = %q\n[volumes.pics]\npath = %q\nmode = \"mutable\"\n", m.hubDB, m.hubPics))
	m.endpoint = m.serveHub()
	m.lapCfg = writeCheckConfig(t, "")
	m.configure(`sync_to = ["hub"]`, "")
	return m
}

func (m *laptopAndHub) serveHub() string {
	m.t.Helper()
	cfg, err := config.Load(m.hubCfg)
	if err != nil {
		m.t.Fatal(err)
	}
	hub, err := store.OpenWithOptions(m.hubDB, store.OpenOptions{NodeName: "hub"})
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { _ = hub.Close() })
	srv, err := agent.New(agent.Config{Listen: "127.0.0.1:0", Token: "test-token", Version: "test",
		Live: config.NewLive(cfg)}, hub)
	if err != nil {
		m.t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if intercept := m.intercept.Load(); intercept == nil || !(*intercept)(w, r) {
			srv.Handler().ServeHTTP(w, r)
		}
	}))
	m.t.Cleanup(ts.Close)
	return ts.URL
}

func (m *laptopAndHub) onRequest(intercept func(http.ResponseWriter, *http.Request) bool) {
	m.intercept.Store(&intercept)
}

// configure writes the laptop's config with the folder's targets and any
// further tables.
func (m *laptopAndHub) configure(targets, tables string) {
	m.t.Helper()
	body := fmt.Sprintf("node_name = \"lap\"\ndb = %q\n[volumes.pics]\npath = %q\n%s\noffload_requires = [\"hub\"]\noffload_min_age = \"0s\"\n"+
		"[nodes.hub]\nendpoint = %q\nauth = { bearer = \"test-token\" }\n%s", m.lapDB, m.pics, targets, m.endpoint, tables)
	if err := os.WriteFile(m.lapCfg, []byte(body), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

func (m *laptopAndHub) lap(args ...string) string {
	m.t.Helper()
	return runCLI(m.t, append([]string{"--config", m.lapCfg}, args...)...)
}

func (m *laptopAndHub) lapErr(args ...string) (string, error) {
	m.t.Helper()
	out, err := runCLIExpectErr(m.t, append([]string{"--config", m.lapCfg}, args...)...)
	return out + err.Error(), err
}

func (m *laptopAndHub) hub(args ...string) {
	m.t.Helper()
	runCLI(m.t, append([]string{"--config", m.hubCfg}, args...)...)
}

// syncAndFree puts the files on the laptop, syncs them to the hub and frees
// them.
func (m *laptopAndHub) syncAndFree(files map[string]string) {
	m.t.Helper()
	writeTree(m.t, m.pics, files)
	m.lap("index", "pics")
	m.lap("sync", "pics", "--to", "hub")
	m.lap("offload", "pics", ".")
	for rel := range files {
		if _, err := os.Lstat(filepath.Join(m.pics, rel)); !os.IsNotExist(err) {
			m.t.Fatalf("%s was not freed: %v", rel, err)
		}
	}
}

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, abs, body)
	}
}

// readFiles is every file of dir by its slash path, without the marker.
func readFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == ".squirrel-volume" {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(readFile(t, path))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func wantTree(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	got := readFiles(t, dir)
	for rel, body := range want {
		if got[rel] != body {
			t.Errorf("%s = %q, want %q", rel, got[rel], body)
		}
	}
	for rel := range got {
		if _, ok := want[rel]; !ok {
			t.Errorf("unexpected file %s", rel)
		}
	}
}

func TestCLIRestoreFromAMachineBringsFreedFilesBack(t *testing.T) {
	m := newLaptopAndHub(t)
	writeTree(t, m.pics, map[string]string{"deleted.txt": "deleted on purpose"})
	m.lap("index", "pics")
	m.lap("sync", "pics")
	if err := os.Remove(filepath.Join(m.pics, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"a.txt": "alpha", "sub/copy.txt": "alpha", "sub/renamed.txt": "renamed", "empty.txt": ""}
	m.syncAndFree(files)
	if err := os.Rename(filepath.Join(m.hubPics, "sub", "renamed.txt"), filepath.Join(m.hubPics, "elsewhere.txt")); err != nil {
		t.Fatal(err)
	}
	m.hub("index", "pics")

	out := m.lap("restore", "pics", "--in-place", "--dry-run")
	if !strings.Contains(out, "transferred=4 ") {
		t.Errorf("dry run:\n%s", out)
	}
	if got := readFiles(t, m.pics); len(got) != 0 {
		t.Fatalf("a dry run placed %v", got)
	}

	out = m.lap("restore", "pics", "--in-place")
	wantTree(t, m.pics, files)
	wantContains(t, out, "hub → pics", "status=success", "transferred=4 ",
		`hub holds 1 file(s) of this folder that this index doesn't have, such as "elsewhere.txt"`)
	if out := m.lap("restore", "pics", "--from", "hub", "--in-place"); !strings.Contains(out, "transferred=0 already_correct=4 ") {
		t.Errorf("the same command again:\n%s", out)
	}
}

func TestCLIRestoreFromAMachineNamesWhatItCannotSend(t *testing.T) {
	m := newLaptopAndHub(t)
	m.syncAndFree(map[string]string{"lost.txt": "lost", "changed.txt": "changed", "marked.txt": "marked", "kept.txt": "kept"})
	if err := os.Remove(filepath.Join(m.hubPics, "marked.txt")); err != nil {
		t.Fatal(err)
	}
	m.hub("index", "pics")
	if err := os.Remove(filepath.Join(m.hubPics, "lost.txt")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(m.hubPics, "changed.txt"), "CHANGED on the hub")

	out, _ := m.lapErr("restore", "pics", "--in-place")

	wantTree(t, m.pics, map[string]string{"kept.txt": "kept"})
	wantContains(t, out, "status=partial", "transferred=1 ", "errors=3 ",
		"error lost.txt: ", "gone from its disk", "error changed.txt: ", "changed since it was indexed",
		"error marked.txt: ", "no file with this content", "hub marks 1 file(s) of this folder as missing",
		"`squirrel query --missing` on hub")
}

// TestCLIRestoreFromAMachineWithAnotherVersion: the hub indexed a change of a
// file which the laptop freed before it.
func TestCLIRestoreFromAMachineWithAnotherVersion(t *testing.T) {
	m := newLaptopAndHub(t)
	m.syncAndFree(map[string]string{"changed.txt": "freed version"})
	writeTestFile(t, filepath.Join(m.hubPics, "changed.txt"), "edited on the hub")
	m.hub("index", "pics")

	out, _ := m.lapErr("restore", "pics", "--in-place")

	wantContains(t, out, "error changed.txt: ", "hub holds another version at this path now")
}

// TestCLIRestoreFromAMachineAgainAfterAnInterruption: a connection that breaks
// leaves whole files and no partial one, three in a row end the run, and the
// same command fetches what is still missing.
func TestCLIRestoreFromAMachineAgainAfterAnInterruption(t *testing.T) {
	m := newLaptopAndHub(t)
	files := map[string]string{"a.txt": "alpha", "b.txt": "beta", "c.txt": "gamma", "d.txt": "delta", "e.txt": "epsilon"}
	m.syncAndFree(files)
	var fetches atomic.Int64
	m.onRequest(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/fetch" || fetches.Add(1) == 1 {
			return false
		}
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("half"))
		panic(http.ErrAbortHandler)
	})

	out, _ := m.lapErr("restore", "pics", "--in-place")

	wantContains(t, out, "status=partial", "transferred=1 ", "3 transfers in a row failed")
	if got := readFiles(t, m.pics); len(got) != 1 {
		t.Errorf("after the interruption the folder holds %v", got)
	}
	m.intercept.Store(nil)
	if out := m.lap("restore", "pics", "--in-place"); !strings.Contains(out, "transferred=4 already_correct=1 ") {
		t.Errorf("the same command again:\n%s", out)
	}
	wantTree(t, m.pics, files)
}

func TestCLIRestoreFromAMachineKeepsAnEdit(t *testing.T) {
	m := newLaptopAndHub(t)
	m.syncAndFree(map[string]string{"a.txt": "alpha"})
	writeTestFile(t, filepath.Join(m.pics, "a.txt"), "written since")

	m.lap("restore", "pics", "--in-place")

	got := readFiles(t, m.pics)
	if got["a.txt"] != "alpha" || len(got) != 2 {
		t.Fatalf("folder = %v", got)
	}
	for rel, body := range got {
		if rel != "a.txt" && (!strings.HasPrefix(rel, ".squirrel-restore-history/run-") || body != "written since") {
			t.Errorf("%s = %q", rel, body)
		}
	}
}

// TestCLIRestoreKeepsAFileSavedWhileItRuns: into an empty folder, so without
// --in-place, a file saved there before the restore reaches its path moves to
// the restore history.
func TestCLIRestoreKeepsAFileSavedWhileItRuns(t *testing.T) {
	m := newLaptopAndHub(t)
	m.syncAndFree(map[string]string{"a.txt": "alpha", "zz.txt": "from the hub"})
	m.onRequest(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/sync/fetch" {
			m.intercept.Store(nil)
			writeTestFile(t, filepath.Join(m.pics, "zz.txt"), "saved meanwhile")
		}
		return false
	})

	m.lap("restore", "pics", "--from", "hub")

	got := readFiles(t, m.pics)
	if got["zz.txt"] != "from the hub" || !slices.Contains(slices.Collect(maps.Values(got)), "saved meanwhile") {
		t.Fatalf("folder = %v", got)
	}
}

// TestCLIRestoreThroughALinkToTheFolder: --to with a link to the folder is a
// restore into the folder.
func TestCLIRestoreThroughALinkToTheFolder(t *testing.T) {
	m := newLaptopAndHub(t)
	m.syncAndFree(map[string]string{"a.txt": "alpha"})
	writeTestFile(t, filepath.Join(m.pics, "a.txt"), "written since")
	link := filepath.Join(m.root, "link")
	if err := os.Symlink(m.pics, link); err != nil {
		t.Fatal(err)
	}

	out, _ := m.lapErr("restore", "pics", "--to", link)
	wantContains(t, out, "is not empty")

	s, err := store.Open(m.lapDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	vol, err := s.GetVolumeByName(t.Context(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := s.LockOffload(vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, _ = m.lapErr("restore", "pics", "--to", link, "--in-place")
	wantContains(t, out, "an offload or a restore of this folder is already running")
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	m.lap("restore", "pics", "--to", link, "--in-place")
	got := readFiles(t, m.pics)
	if got["a.txt"] != "alpha" || !slices.Contains(slices.Collect(maps.Values(got)), "written since") {
		t.Fatalf("folder = %v", got)
	}
}

// TestCLIRestoreFromAMachineWithAnEmptyIndex says why nothing came.
func TestCLIRestoreFromAMachineWithAnEmptyIndex(t *testing.T) {
	m := newLaptopAndHub(t)
	writeTree(t, m.hubPics, map[string]string{"unindexed.txt": "on the disk only"})

	out := m.lap("restore", "pics", "--from", "hub")

	wantContains(t, out, "hub lists no file of this folder", "`squirrel index pics` there first")
}

// TestCLISyncStaysRefusedAfterAFailedFirstRestore: a restore which never got the
// hub's list leaves a rebuilt laptop's run numbers where they are.
func TestCLISyncStaysRefusedAfterAFailedFirstRestore(t *testing.T) {
	m := newLaptopAndHub(t)
	writeTree(t, m.pics, map[string]string{"a.txt": "version one"})
	m.lap("index", "pics")
	m.lap("sync", "pics")
	writeTree(t, m.pics, map[string]string{"a.txt": "version two"})
	m.lap("index", "pics")
	m.lap("sync", "pics")
	m.loseTheLaptop()
	writeTree(t, m.pics, map[string]string{"a.txt": "version one"})
	m.lap("index", "pics")
	m.onRequest(func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "down", http.StatusBadGateway)
		return true
	})

	start := time.Now().Unix()
	out, _ := m.lapErr("restore", "pics", "--from", "hub", "--in-place")
	wantContains(t, out, "status=failed")
	m.intercept.Store(nil)

	wantContains(t, m.lap("runs"), "restore", "failed")
	if runs := indexedRunIDs(t, m.lapDB); slices.Max(runs) >= start {
		t.Errorf("run numbers %v after a restore that failed at %d", runs, start)
	}
	out, _ = m.lapErr("sync", "pics")
	wantContains(t, out, "is not above run")
	if got := readFiles(t, m.hubPics)["a.txt"]; got != "version two" {
		t.Errorf("hub a.txt = %q", got)
	}
}

// TestCLIRestoreFromAMachineThatRefuses: an older squirrel on the other machine
// and a wrong token end the run before anything is written.
func TestCLIRestoreFromAMachineThatRefuses(t *testing.T) {
	m := newLaptopAndHub(t)
	m.syncAndFree(map[string]string{"a.txt": "alpha", "b.txt": "beta", "c.txt": "gamma", "d.txt": "delta"})
	for name, c := range map[string]struct {
		path  string
		code  int
		want  string
		asked int64
	}{
		"an older hub":              {"/v1/sync/files", 404, "hub needs a newer squirrel", 1},
		"an older hub in the fetch": {"/v1/sync/fetch", 404, "hub needs a newer squirrel", 1},
		"a wrong token":             {"/v1/sync/fetch", 401, "401", 1},
		"a forbidden one":           {"/v1/sync/files", 403, "403", 1},
		"a hub that keeps failing":  {"/v1/sync/fetch", 500, "3 transfers in a row failed, giving up", 3},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int64
			m.onRequest(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != c.path {
					return false
				}
				asked.Add(1)
				http.Error(w, "404 page not found", c.code)
				return true
			})
			out, _ := m.lapErr("restore", "pics", "--in-place")
			wantContains(t, out, c.want)
			if got := readFiles(t, m.pics); len(got) != 0 || asked.Load() != c.asked {
				t.Errorf("asked %d times, folder holds %v", asked.Load(), got)
			}
		})
	}
}

// TestCLIRestoreFromAMachineRefusesAHostileList: a path that leaves the folder
// or lies in a reserved place fails that one file, and nothing is written there.
func TestCLIRestoreFromAMachineRefusesAHostileList(t *testing.T) {
	m := newLaptopAndHub(t)
	digest := blake3.Sum256([]byte("x"))
	for _, path := range []string{"../escaped", "/etc/escaped", "sub/../../escaped", "", ".", ".squirrel-history/x",
		".Squirrel-History/x", ".squirrel-restore-history/run-1/x", ".squirrel-index", ".squirrel-volume", ".squirrel-volume.tmp"} {
		t.Run(path, func(t *testing.T) {
			m.onRequest(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v1/sync/files" {
					_, _ = fmt.Fprintf(w, `{"files":[{"path":"fine.txt","blake3":%[2]q,"size":1},{"path":%[1]q,"blake3":%[2]q,"size":1}]}`,
						path, hex.EncodeToString(digest[:]))
				} else {
					_, _ = w.Write([]byte("x"))
				}
				return true
			})
			target := filepath.Join(t.TempDir(), "into", "pics")
			out, _ := m.lapErr("restore", "pics", "--to", target)
			wantContains(t, out, "status=partial", "a restore must not write this path")
			got := readFiles(t, filepath.Dir(filepath.Dir(target)))
			if want := map[string]string{"into/pics/fine.txt": "x"}; !maps.Equal(got, want) {
				t.Errorf("placed %v, want %v", got, want)
			}
		})
	}
}

// TestCLIRebuiltLaptop runs the commands of the disaster runbooks for a laptop
// which lost its index and its folder, and which is set up again under its old
// name.
func TestCLIRebuiltLaptop(t *testing.T) {
	m := newLaptopAndHub(t)
	writeTree(t, m.pics, map[string]string{"here.txt": "still on the old laptop"})
	m.syncAndFree(map[string]string{"freed.txt": "freed", "sub/deep.txt": "deep"})
	writeTree(t, m.pics, map[string]string{"late.txt": "late"})
	m.lap("index", "pics")
	m.lap("sync", "pics")
	writeTree(t, m.hubPics, map[string]string{"other-machine.txt": "from another machine"})
	m.hub("index", "pics")
	onHub := readFiles(t, m.hubPics)

	if err := os.RemoveAll(filepath.Dir(m.lapDB)); err != nil {
		t.Fatal(err)
	}
	writeTree(t, m.pics, map[string]string{"stray.txt": "stray", "late.txt": "another late"})
	m.lap("index", "pics")

	out, _ := m.lapErr("sync", "pics")
	wantContains(t, out, "is not above run", `node name "lap"`)
	wantTree(t, m.hubPics, onHub)

	start := time.Now().Unix()
	out = m.lap("restore", "pics", "--from", "hub", "--in-place")
	wantContains(t, out, "status=success")
	m.lap("index", "pics")
	out = m.lap("sync", "pics")
	wantContains(t, out, "status=success", "conflicts=0")

	want := map[string]string{"stray.txt": "stray"}
	for rel, body := range onHub {
		want[rel] = body
	}
	got := readFiles(t, m.pics)
	for rel, body := range want {
		if got[rel] != body {
			t.Errorf("laptop %s = %q, want %q", rel, got[rel], body)
		}
	}
	wantTree(t, m.hubPics, want)
	if runs := indexedRunIDs(t, m.lapDB); slices.Max(runs) < start {
		t.Errorf("run numbers %v after a restore at %d", runs, start)
	}
}

func indexedRunIDs(t *testing.T, db string) []int64 {
	t.Helper()
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	runs, err := s.ListRuns(t.Context(), store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	return ids
}

// withBackup sets up the laptop with a destination beside its hub.
func withBackup(t *testing.T, layout string) *laptopAndHub {
	t.Helper()
	m := newLaptopAndHub(t)
	dest := filepath.Join(m.root, "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	m.configure(`sync_to = ["backup", "hub"]`,
		fmt.Sprintf("[destinations.backup]\ntype = \"local\"\nformat = %q\nroot = %q\n", layout, dest))
	if layout == config.FormatEncrypted {
		writeTestKey(t, m.lapCfg)
	}
	writeTree(t, m.pics, map[string]string{"a.txt": "version one"})
	m.lap("index", "pics")
	m.lap("sync", "pics", "--init")
	return m
}

func (m *laptopAndHub) loseTheLaptop() {
	m.t.Helper()
	if err := os.RemoveAll(filepath.Dir(m.lapDB)); err != nil {
		m.t.Fatal(err)
	}
}

// TestCLISyncAfterAWholeRestoreFromAnOlderCopy follows the output of a whole-computer restore: the hub
// gives the newer version and the file the restored index has never heard of,
// and the first sync to each target works and leaves nothing older on the hub.
func TestCLISyncAfterAWholeRestoreFromAnOlderCopy(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := withBackup(t, layout)
			m.lap("sync", "pics", "--to", "backup")
			newer := map[string]string{"a.txt": "version two", "new.txt": "new since the copy"}
			writeTree(t, m.pics, newer)
			m.lap("index", "pics")
			for range 3 {
				m.lap("sync", "pics", "--to", "hub")
			}

			m.loseTheLaptop()
			out := m.lap("restore", "--whole-computer", "--from", "backup", "--execute", "--yes")
			wantContains(t, out, "`squirrel restore pics --from hub --in-place`, `squirrel index pics`, then `squirrel sync --to hub`")
			if strings.Contains(out, "would move backwards") {
				t.Errorf("the restore still advises to run the sync again:\n%s", out)
			}
			m.lap("restore", "pics", "--from", "hub", "--in-place")
			got := readFiles(t, m.pics)
			for rel, body := range newer {
				if got[rel] != body {
					t.Errorf("after the restore %s = %q, want %q", rel, got[rel], body)
				}
			}
			m.lap("index", "pics")
			wantContains(t, m.lap("sync", "pics", "--to", "hub"), "status=success", "conflicts=0")
			onHub := readFiles(t, m.hubPics)
			maps.DeleteFunc(onHub, func(rel, _ string) bool { return strings.HasPrefix(rel, ".squirrel-history/") })
			if !maps.Equal(onHub, newer) {
				t.Errorf("hub holds %v, want %v", onHub, newer)
			}
			m.lap("verify", "backup")
			wantContains(t, m.lap("sync", "pics", "--to", "backup"), "status=success")
		})
	}
}

// TestCLIRestoreAfterAWholeRestoreFromACopyMadeBeforeTheFirstSyncToTheHubWarns pins
// that such a copy takes no version from the hub over its own: the restore names
// what it leaves there.
func TestCLIRestoreAfterAWholeRestoreFromACopyMadeBeforeTheFirstSyncToTheHubWarns(t *testing.T) {
	m := withBackup(t, "mirror")
	writeTree(t, m.pics, map[string]string{"a.txt": "version two", "new.txt": "new since the copy"})
	m.lap("index", "pics")
	m.lap("sync", "pics", "--to", "hub")
	m.loseTheLaptop()
	m.lap("restore", "--whole-computer", "--from", "backup", "--execute", "--yes")

	out := m.lap("restore", "pics", "--from", "hub", "--in-place")

	wantContains(t, out, `hub holds other content at 1 path(s) of this folder, such as "a.txt"`,
		`hub holds 1 file(s) of this folder that this index doesn't have, such as "new.txt"`)
	wantTree(t, m.pics, map[string]string{"a.txt": "version one"})
}

func TestCLIPackedPushAfterAnOlderSnapshot(t *testing.T) {
	m := withBackup(t, "encrypted")
	older := newestSnapshot(t, filepath.Join(m.root, "dest"))
	for i := range 6 {
		writeTree(t, m.pics, map[string]string{fmt.Sprintf("later-%d.txt", i): fmt.Sprintf("file %d", i)})
		m.lap("index", "pics")
		m.lap("sync", "pics", "--to", "backup")
	}

	m.loseTheLaptop()
	m.lap("restore", "--whole-computer", "--from", "backup", "--snapshot", older, "--execute", "--yes")
	m.lap("index", "pics")
	for i := range 3 {
		writeTree(t, m.pics, map[string]string{fmt.Sprintf("after-%d.txt", i): fmt.Sprintf("written after the restore %d", i)})
		m.lap("index", "pics")
		wantContains(t, m.lap("sync", "pics", "--to", "backup"), "status=success")
	}
}

// newestSnapshot is the name of the index copy pics' last push left on dest.
func newestSnapshot(t *testing.T, dest string) string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), "index-") && strings.HasSuffix(d.Name(), ".db") {
			names = append(names, d.Name())
		}
		return err
	})
	if err != nil || len(names) == 0 {
		t.Fatalf("no index snapshot under %s: %v", dest, err)
	}
	slices.Sort(names)
	return names[len(names)-1]
}

func TestCLIRestoreFromWhichMachine(t *testing.T) {
	m := newLaptopAndHub(t)
	m.syncAndFree(map[string]string{"a.txt": "alpha"})
	dest := t.TempDir()
	destination := fmt.Sprintf("[destinations.disk]\ntype = \"local\"\nformat = \"mirror\"\nroot = %q\n", dest)

	m.configure(`sync_to = ["disk", "hub"]`, destination)
	out, _ := m.lapErr("restore", "pics", "--in-place")
	wantContains(t, out, "pick one", "--from")

	out, _ = m.lapErr("restore", "pics", "--in-place", "--from", "nobody")
	wantContains(t, out, `"nobody"`)

	m.configure(`sync_to = ["disk"]`, destination)
	m.lap("restore", "pics", "--from", "hub", "--in-place")
	wantTree(t, m.pics, map[string]string{"a.txt": "alpha"})
}
