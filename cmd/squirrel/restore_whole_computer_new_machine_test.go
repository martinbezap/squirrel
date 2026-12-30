package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/volmark"
)

// lostMachine is one machine's volumes and index, synced to a local
// destination that outlives it.
type lostMachine struct {
	root    string
	cfgPath string
	home    string
	dest    string
	newDB   string
	volumes []string
	files   map[string]map[string]string
}

// loseMachine is loseMachineAfter with a mirror and nothing done before the loss.
func loseMachine(t *testing.T, volumes ...string) lostMachine {
	t.Helper()
	return loseMachineAfter(t, "format = \"mirror\"\n", nil, volumes...)
}

// loseMachineAfter indexes and syncs the volumes in one sync invocation to a
// destination with the extra settings, runs beforeLoss on the synced machine,
// then loses it.
func loseMachineAfter(t *testing.T, destSettings string, beforeLoss func(lostMachine), volumes ...string) lostMachine {
	t.Helper()
	m := newMachine(t, destSettings, volumes...)
	m.indexAndSync(t, "--init")
	if beforeLoss != nil {
		beforeLoss(m)
	}
	m.lose(t)
	return m
}

// newMachine writes the config and the first two files of each volume, with
// one destination that has the extra settings.
func newMachine(t *testing.T, destSettings string, volumes ...string) lostMachine {
	t.Helper()
	root := t.TempDir()
	m := lostMachine{
		root:    root,
		home:    filepath.Join(root, "machine"),
		dest:    filepath.Join(root, "dest"),
		newDB:   filepath.Join(root, "new-machine", "index.db"),
		volumes: volumes,
	}
	if err := os.MkdirAll(m.dest, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "node_name = \"thisnode\"\n" +
		"db = \"" + filepath.Join(m.home, "index.db") + "\"\n\n" +
		"[destinations.backup]\ntype = \"local\"\nroot = \"" + m.dest + "\"\n" + destSettings
	for _, v := range volumes {
		if err := os.MkdirAll(filepath.Join(m.path(v), "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(m.path(v), "a.txt"), v+" alpha")
		writeTestFile(t, filepath.Join(m.path(v), "sub", "b.txt"), v+" beta")
		body += "\n[volumes." + v + "]\npath = \"" + m.path(v) + "\"\nsync_to = [\"backup\"]\noffload_requires = [\"backup\"]\n"
	}
	m.cfgPath = writeCheckConfig(t, body)
	if declaresEncrypted(body) {
		giveCheckedTestKey(t, m.cfgPath)
	}
	return m
}

func (m lostMachine) indexAndSync(t *testing.T, syncFlags ...string) {
	t.Helper()
	for _, v := range m.volumes {
		runCLI(t, "--config", m.cfgPath, "index", v)
	}
	runCLI(t, append([]string{"--config", m.cfgPath, "sync"}, syncFlags...)...)
}

// lose deletes everything the machine held, its key file included, leaving the
// config and the destination. The test key stays, as a password manager keeps
// it.
func (m lostMachine) lose(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(m.home); err != nil {
		t.Fatal(err)
	}
	beside, err := os.ReadDir(filepath.Dir(m.cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range beside {
		path := filepath.Join(filepath.Dir(m.cfgPath), e.Name())
		if path == m.cfgPath || holdsTestKey(path) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
}

func (m lostMachine) path(volume string) string { return filepath.Join(m.home, volume) }

// args prefixes a command line with the new machine's config and index.
func (m lostMachine) args(args ...string) []string {
	return append([]string{"--config", m.cfgPath, "--db", m.newDB}, args...)
}

func (m lostMachine) wholeRestoreArgs() []string {
	return m.args("restore", "--whole-computer", "--from", "backup", "--execute", "--yes")
}

func (m lostMachine) checkRestored(t *testing.T, volume string) {
	t.Helper()
	m.checkTree(t, volume, m.path(volume))
}

// checkTree asserts that dir holds every file the volume had.
func (m lostMachine) checkTree(t *testing.T, volume, dir string) {
	t.Helper()
	for rel, want := range map[string]string{"a.txt": volume + " alpha", "sub/b.txt": volume + " beta"} {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Errorf("%s/%s = %q, %v; want %q", volume, rel, got, err, want)
		}
	}
}

// TestWholeRestoreOnANewMachine: with only the config, one run brings
// back every file of every volume, whether its folder is missing, empty or
// holding only what a killed write of its marker left, and an index that
// records each volume's sync, so the next one goes through.
func TestWholeRestoreOnANewMachine(t *testing.T) {
	m := loseMachine(t, "docs", "photos")
	t.Setenv("TMPDIR", "/nonexistent")
	if err := os.MkdirAll(m.path("photos"), 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(m.path("photos"), volmark.TempName)
	writeTestFile(t, leftover, `{"vol`)

	out := runCLI(t, m.wholeRestoreArgs()...)

	if _, err := os.Lstat(leftover); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the leftover of a killed marker write is still there (err=%v)", err)
	}
	if !strings.Contains(out, "restore complete") {
		t.Errorf("restore did not complete:\n%s", out)
	}
	for _, v := range m.volumes {
		m.checkRestored(t, v)
		marker, err := volmark.Read(m.path(v))
		if err != nil || marker.Volume != v || marker.Node != "thisnode" {
			t.Errorf("%s marker = %+v, %v; want volume %s of node thisnode", v, marker, err, v)
		}
	}
	runCLI(t, m.args("sync")...)
}

// TestWholeRestoreALostMachineFromItsKit: a machine that pushed to an encrypted
// destination comes back from the recovery kit, the config and the destination,
// files written under an older key included, and pushes on. Without the kit
// the same restore is refused.
func TestWholeRestoreALostMachineFromItsKit(t *testing.T) {
	m, kit := loseEncryptedMachine(t)

	m.checkRefusedWithoutKit(t)

	if err := os.WriteFile(keys.Path(m.cfgPath), []byte(kit), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, m.wholeRestoreArgs()...)
	for _, v := range m.volumes {
		got := readTree(t, m.path(v))
		delete(got, volmark.MarkerName)
		if !maps.Equal(got, m.files[v]) {
			t.Errorf("%s holds %v, want %v byte for byte", v, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(m.files[v])))
		}
	}
	got := openWithoutSquirrel(t, kit, m.dest, "backup", "docs", "large.bin")
	if string(got) != m.files["docs"]["large.bin"] {
		t.Errorf("docs/large.bin opened without squirrel is %d other bytes", len(got))
	}
	m.checkPushesOn(t)
}

// loseEncryptedMachine loses a machine that pushed small and large files to an
// encrypted packed destination, added a key, and pushed more. It returns the
// recovery kit that `key new` showed last.
func loseEncryptedMachine(t *testing.T) (lostMachine, string) {
	t.Helper()
	m := newMachine(t, "format = \"encrypted\"\n", "docs", "photos")
	useFakeTerminal(t)
	if err := os.Remove(filepath.Join(filepath.Dir(m.cfgPath), "key.txt")); err != nil {
		t.Fatal(err)
	}
	m.loseIndex(t)
	m.newKey(t)
	for _, v := range m.volumes {
		writeRandomFile(t, filepath.Join(m.path(v), "large.bin"))
	}
	m.indexAndSync(t, "--init")
	kit := m.newKey(t)
	for _, v := range m.volumes {
		writeRandomFile(t, filepath.Join(m.path(v), "sub", "later.bin"))
		writeTestFile(t, filepath.Join(m.path(v), "later.txt"), v+" under the second key")
	}
	m.indexAndSync(t)
	m.files = map[string]map[string]string{}
	for _, v := range m.volumes {
		m.files[v] = readTree(t, m.path(v))
		delete(m.files[v], volmark.MarkerName)
	}
	m.lose(t)
	return m, kit
}

// newKey runs `key new` and returns the kit it showed, as a password manager
// keeps it.
func (m lostMachine) newKey(t *testing.T) string {
	t.Helper()
	shown, err := keyFixture{t: t, configPath: m.cfgPath}.keyNew(pastesShownKit)
	if err != nil {
		t.Fatalf("key new: %v\n%s", err, shown)
	}
	return strings.ReplaceAll(shownKit(shown), "\r\n", "\n")
}

func (m lostMachine) checkRefusedWithoutKit(t *testing.T) {
	t.Helper()
	config := filepath.Dir(m.cfgPath)
	root, beside := readTree(t, m.root), readTree(t, config)

	_, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)

	if !strings.Contains(err.Error(), "there is no key file") {
		t.Errorf("error = %v; want it to ask for the key file", err)
	}
	if !maps.Equal(readTree(t, m.root), root) || !maps.Equal(readTree(t, config), beside) {
		t.Errorf("the refused restore wrote something")
	}
}

// checkPushesOn asserts that the restored index takes a new file, pushes it
// and verifies clean.
func (m lostMachine) checkPushesOn(t *testing.T) {
	t.Helper()
	writeRandomFile(t, filepath.Join(m.path("docs"), "after.bin"))
	runCLI(t, m.args("index", "docs")...)
	runCLI(t, m.args("sync")...)
	runCLI(t, m.args("verify", "backup")...)

	scratch := t.TempDir()
	runCLI(t, m.args("restore", "docs", "--from", "backup", "--to", scratch)...)
	if readTree(t, scratch)["after.bin"] != readTree(t, m.path("docs"))["after.bin"] {
		t.Errorf("the file pushed after the restore does not come back")
	}
}

// objectSize is the size from which a packed destination stores a file as an
// object of its own.
const objectSize = 4 << 20

// asObject pads content to objectSize.
func asObject(content string) string {
	return content + strings.Repeat("\x00", max(0, objectSize-len(content)))
}

// growToObjects pads every file of m's volumes to objectSize, so that each is
// stored as an object of its own.
func (m lostMachine) growToObjects(t *testing.T) {
	t.Helper()
	for _, v := range m.volumes {
		err := filepath.WalkDir(m.path(v), func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			writeTestFile(t, path, asObject(string(readTestFile(t, path))))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func writeRandomFile(t *testing.T, path string) {
	t.Helper()
	content := make([]byte, objectSize)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(content))
}

// readTree maps every file under dir to its content, and every directory, as
// its path with a trailing slash, to "".
func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if e.IsDir() {
			tree[filepath.ToSlash(rel)+"/"] = ""
			return nil
		}
		content, err := os.ReadFile(path)
		tree[filepath.ToSlash(rel)] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// TestWholeRestoreBringsBackOffloadedFiles: the index a new machine restores
// holds files offloaded on the lost one, and the whole-computer restore brings them back like
// the rest. "docs" is offloaded whole and "photos" in part.
func TestWholeRestoreBringsBackOffloadedFiles(t *testing.T) {
	for _, tc := range []struct{ name, destSettings string }{
		{"mirror", "format = \"mirror\"\n"},
		{"encrypted", "format = \"encrypted\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			large := filepath.Join("docs", "sub", "large.bin")
			var content []byte
			m := loseMachineAfter(t, tc.destSettings, func(m lostMachine) {
				writeRandomFile(t, filepath.Join(m.home, large))
				content = readTestFile(t, filepath.Join(m.home, large))
				m.indexAndSync(t)
				runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")
				runCLI(t, "--config", m.cfgPath, "offload", "photos", "sub")
				for _, gone := range []string{"docs/a.txt", "docs/sub/b.txt", "photos/sub/b.txt"} {
					if _, err := os.Stat(filepath.Join(m.home, gone)); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("%s was not offloaded (err=%v)", gone, err)
					}
				}
				runCLI(t, "--config", m.cfgPath, "sync")
			}, "docs", "photos")

			runCLI(t, m.wholeRestoreArgs()...)

			for _, v := range m.volumes {
				m.checkRestored(t, v)
			}
			if !bytes.Equal(readTestFile(t, filepath.Join(m.home, large)), content) {
				t.Errorf("%s came back changed", large)
			}
		})
	}
}

// TestWholeRestoreRefusesAnOccupiedFolder: a folder the restore may not claim stops
// phase 2 before any folder is created or any volume restored.
func TestWholeRestoreRefusesAnOccupiedFolder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		file   string
		body   string
		reason string
	}{
		{"files without a marker", "mine.txt", "keep me", "holds mine.txt"},
		{"marker of another volume", volmark.MarkerName, `{"volume":"music"}`, `names "music"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := loseMachine(t, "docs", "photos")
			if err := os.MkdirAll(m.path("photos"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(m.path("photos"), tc.file), tc.body)

			out, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)

			if !strings.Contains(err.Error(), tc.reason) || !strings.Contains(err.Error(), "photos") {
				t.Errorf("error = %v; want it to name photos and say %q", err, tc.reason)
			}
			if !strings.Contains(err.Error(), unfinishedRestoreWarning) {
				t.Errorf("error = %v; want the warning for an unfinished restore", err)
			}
			if strings.Contains(out, "restoring ") {
				t.Errorf("a volume was restored before the refusal:\n%s", out)
			}
			if _, err := os.Stat(m.path("docs")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("docs folder was created before the refusal (err=%v)", err)
			}
			entries, err := os.ReadDir(m.path("photos"))
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			got, err := os.ReadFile(filepath.Join(m.path("photos"), tc.file))
			if !slices.Equal(names, []string{tc.file}) || err != nil || string(got) != tc.body {
				t.Errorf("photos = %v with %q (%v); want it untouched", names, got, err)
			}

			if err := os.Remove(filepath.Join(m.path("photos"), tc.file)); err != nil {
				t.Fatal(err)
			}
			runCLI(t, m.wholeRestoreArgs()...)
			m.checkRestored(t, "docs")
			m.checkRestored(t, "photos")
		})
	}
}

// TestWholeRestoreDeclinedBeforeTheVolumesWarns: the index is already installed when
// phase 2 asks, so a run that ends there warns like any unfinished restore.
func TestWholeRestoreDeclinedBeforeTheVolumesWarns(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []string
		fails   bool
	}{
		"no":        {[]string{"y\n", "n\n"}, false},
		"no answer": {[]string{"y\n"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := loseMachine(t, "docs")
			var out bytes.Buffer
			root := newRootCmd()
			root.SetOut(&out)
			root.SetErr(&out)
			root.SetIn(&answerReader{answers: tc.answers})
			root.SetArgs(m.args("restore", "--whole-computer", "--from", "backup", "--execute"))

			err := root.Execute()

			if (err != nil) != tc.fails {
				t.Fatalf("error = %v, want one for a missing answer alone\n%s", err, out.String())
			}
			if tc.fails {
				wantContains(t, err.Error(), "no answer read, so the index is installed and no folder is restored",
					"run the same command again and answer, or pass --yes", unfinishedRestoreWarning)
			}
			if got := strings.Count(out.String(), unfinishedRestoreWarning); got != 1 {
				t.Errorf("the advice is said %d times, want once:\n%s", got, out.String())
			}

			if !strings.Contains(out.String(), unfinishedRestoreWarning) {
				t.Errorf("no warning for an unfinished restore:\n%s", out.String())
			}
			if _, err := os.Stat(m.path("docs")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("docs was restored without a yes (err=%v)", err)
			}
		})
	}
}

// answerReader hands out one typed line per read, as a terminal does.
type answerReader struct{ answers []string }

func (r *answerReader) Read(p []byte) (int, error) {
	if len(r.answers) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.answers[0])
	r.answers = r.answers[1:]
	return n, nil
}

// TestSecondWholeRestoreFinishesAnInterruptedOne: a volume that cannot be restored,
// because its copy is damaged or it was never synced, is named in the error
// and leaves every other volume restored. Running the restore again after the
// cause is fixed restores the rest, and keeps a local file that differs from
// the index in the restore history.
func TestSecondWholeRestoreFinishesAnInterruptedOne(t *testing.T) {
	m := loseMachine(t, "docs", "music", "photos")
	copyOnDest := filepath.Join(m.dest, "music", "sub", "b.txt")
	writeTestFile(t, copyOnDest, "damaged")
	synced, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, string(synced)+"\n[volumes.art]\npath = \""+m.path("art")+"\"\nsync_to = [\"backup\"]\n")

	out, err := runCLIExpectErr(t, m.wholeRestoreArgs()...)
	if !strings.Contains(out, ".squirrel-restore-history/") {
		t.Errorf("plan does not say where replaced files go:\n%s", out)
	}
	for _, want := range []string{"restore art", "restore music", "every other volume of the plan is restored", "run the same command again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v; want it to mention %q", err, want)
		}
	}
	for _, v := range []string{"docs", "photos"} {
		m.checkRestored(t, v)
		if strings.Contains(err.Error(), "restore "+v) {
			t.Errorf("error = %v; %s was restored", err, v)
		}
	}
	if strings.Contains(out, "restore complete") {
		t.Errorf("restore reported complete:\n%s", out)
	}

	writeTestFile(t, m.cfgPath, string(synced))
	writeTestFile(t, copyOnDest, "music beta")
	writeTestFile(t, filepath.Join(m.path("docs"), "a.txt"), "edited between the runs")
	runCLI(t, m.wholeRestoreArgs()...)

	for _, v := range m.volumes {
		m.checkRestored(t, v)
	}
	kept, err := filepath.Glob(filepath.Join(m.path("docs"), ".squirrel-restore-history", "run-*", "a.txt"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("restore history = %v, %v; want one replaced a.txt", kept, err)
	}
	if got, err := os.ReadFile(kept[0]); err != nil || string(got) != "edited between the runs" {
		t.Errorf("restore history holds %q, %v; want the replaced bytes", got, err)
	}
}

// cancelOnRestored is a command context that is cancelled once path exists,
// as an interrupt during that volume's restore would.
type cancelOnRestored struct {
	context.Context
	cancel context.CancelFunc
	path   string
}

func (c cancelOnRestored) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		c.cancel()
	}
	return c.Context.Err()
}

// TestInterruptedWholeRestoreStartsNoFurtherVolume: a whole-computer restore cancelled during a
// volume's restore stops there and says to run it again.
func TestInterruptedWholeRestoreStartsNoFurtherVolume(t *testing.T) {
	m := loseMachine(t, "docs", "photos")
	isolateConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(m.wholeRestoreArgs())

	err := root.ExecuteContext(cancelOnRestored{ctx, cancel, filepath.Join(m.path("docs"), "a.txt")})

	if err == nil || !strings.Contains(err.Error(), "Run the same command again") {
		t.Errorf("error = %v; want it to say to run the same command again", err)
	}
	if strings.Contains(out.String(), "restoring photos") {
		t.Errorf("a later volume was started:\n%s", out.String())
	}
}

// TestRepeatedWholeRestoreKeepsEveryReplacedFile: every whole-computer restore runs against the
// same index snapshot, so under the same run number. A repeated one leaves
// restored files where they are, and each one that replaces a file adds it to
// the restore history beside the files kept before.
func TestRepeatedWholeRestoreKeepsEveryReplacedFile(t *testing.T) {
	for _, layout := range []string{"mirror", "encrypted"} {
		t.Run(layout, func(t *testing.T) {
			m := loseMachineAfter(t, "format = \""+layout+"\"\n", nil, "docs")
			history := filepath.Join(m.path("docs"), ".squirrel-restore-history")

			runCLI(t, m.wholeRestoreArgs()...)
			runCLI(t, m.wholeRestoreArgs()...)
			if _, err := os.Stat(history); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a second restore of restored files wrote a restore history (err=%v)", err)
			}

			edits := []string{"edit 1", "edit 2", "edit 3"}
			for _, edit := range edits {
				writeTestFile(t, filepath.Join(m.path("docs"), "a.txt"), edit)
				runCLI(t, m.wholeRestoreArgs()...)
			}

			m.checkRestored(t, "docs")
			paths, err := filepath.Glob(filepath.Join(history, "run-*", "a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			var kept []string
			for _, p := range paths {
				body, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				kept = append(kept, string(body))
			}
			slices.Sort(kept)
			if !slices.Equal(kept, edits) {
				t.Errorf("restore history holds %q, want %q", kept, edits)
			}
		})
	}
}
