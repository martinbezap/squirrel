package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

const indexInUse = "another command works on this index: an offload, a destination reset, a db restore or a recover; wait until it has ended, or end its process, then run this command again"

// heldOffload is an offload of the whole folder docs that stops at its first look at a
// destination, with its locks taken and nothing freed yet.
type heldOffload struct {
	letGo  func()
	done   chan struct{}
	report offload.Report
	err    error
}

func holdOffload(t *testing.T, cfgPath, dbPath string) *heldOffload {
	t.Helper()
	const volume = "docs"
	ctx := context.Background()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.OpenWithOptions(dbPath, store.OpenOptions{NodeName: cfg.NodeName})
	if err != nil {
		t.Fatal(err)
	}
	keyRefusal, err := status.KeyRefusal(ctx, s, keys.Path(cfg.Path))
	if err != nil {
		t.Fatal(err)
	}
	vol := cfg.Volumes[volume]
	looking, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	looks := destinationLooks(cfg, vol.Path)
	for name, look := range looks {
		looks[name] = func(ctx context.Context, volume string, files [][]store.Proof) ([]error, error) {
			once.Do(func() { close(looking); <-goOn })
			return look(ctx, volume, files)
		}
	}
	h := &heldOffload{letGo: sync.OnceFunc(func() { close(goOn) }), done: make(chan struct{})}
	go func() {
		defer close(h.done)
		h.report, h.err = offload.Offload(ctx, s, vol.Path, offload.Options{
			Name: volume, Paths: []string{"."}, Require: vol.OffloadRequires,
			RequireDests: cfg.Destinations, Looks: looks, KeyRefusal: keyRefusal,
		})
	}()
	t.Cleanup(func() { h.letGo(); <-h.done; _ = s.Close() })
	select {
	case <-looking:
	case <-h.done:
		t.Fatalf("the offload ended before it looked: %v %+v", h.err, h.report)
	}
	return h
}

func (h *heldOffload) finish(t *testing.T, freed int) {
	t.Helper()
	h.letGo()
	<-h.done
	if h.err != nil || h.report.Offloaded != freed {
		t.Errorf("held offload freed %d files, want %d: %v %+v", h.report.Offloaded, freed, h.err, h.report.Results)
	}
}

// syncedMachine has two folders of two files each, synced to "backup", and an
// index copy to restore from.
func syncedMachine(t *testing.T) (m lostMachine, db, snapshot string) {
	t.Helper()
	m = newMachine(t, "layout = \"mirror\"\n", "docs", "photos")
	m.indexAndSync(t, "--init")
	db = filepath.Join(m.home, "index.db")
	snapshot = filepath.Join(m.root, "snapshot.db")
	runCLI(t, "--config", m.cfgPath, "db", "backup", "--to", snapshot)
	return m, db, snapshot
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCommandsRefuseBesideAWorkingOffload(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	held := holdOffload(t, m.cfgPath, db)
	config := []string{"--config", m.cfgPath}
	commands := [][]string{
		{"destination", "reset", "backup", "--yes"},
		{"destination", "reset", "backup", "--yes", "--forget-offloaded"},
		{"db", "restore", snapshot},
		{"db", "restore", snapshot, "--force"},
		{"recover", "--from", "backup", "--execute", "--yes"},
		{"recover", "--from", "backup", "--execute", "--yes", "--force"},
	}
	before := readFile(t, db)

	for _, command := range commands {
		out, err := runAnyway(append(config, command...))
		if err == nil || !strings.HasSuffix(err.Error(), indexInUse) {
			t.Errorf("%v = %v\n%s", command, err, out)
		}
	}

	if kept, _ := filepath.Glob(db + ".pre-restore-*"); len(kept) != 0 {
		t.Errorf("an index was installed: %v", kept)
	}
	if !bytes.Equal(before, readFile(t, db)) {
		t.Error("a refused command changed the index")
	}
	runCLI(t, append(config, "destination", "reset", "backup", "--dry-run")...)
	held.finish(t, 2)
	out, err := runAnyway(append(config, "db", "restore", snapshot))
	if err != nil {
		t.Errorf("db restore once the offload has ended: %v\n%s", err, out)
	}
}

// TestRestoreThroughASymlinkRefusesBesideAWorkingOffload: the offload opened the
// index through the link, the commands name the link and the file.
func TestRestoreThroughASymlinkRefusesBesideAWorkingOffload(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	link := filepath.Join(m.root, "link.db")
	if err := os.Symlink(db, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	held := holdOffload(t, m.cfgPath, link)

	for _, path := range []string{link, db} {
		out, err := runAnyway([]string{"--config", m.cfgPath, "--db", path, "db", "restore", snapshot, "--force"})
		if err == nil || !strings.HasSuffix(err.Error(), indexInUse) {
			t.Errorf("db restore --db %s = %v\n%s", path, err, out)
		}
	}
	held.finish(t, 2)
}

// TestCommandsRefuseBesideACommandThatHoldsTheIndex holds the lock as db
// restore does.
func TestCommandsRefuseBesideACommandThatHoldsTheIndex(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	install, err := store.LockIndex(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = install.Close() }()

	for _, command := range [][]string{
		{"offload", "docs", "."},
		{"destination", "reset", "backup", "--yes"},
		{"db", "restore", snapshot},
	} {
		out, err := runAnyway(append([]string{"--config", m.cfgPath}, command...))
		if err == nil || !strings.HasSuffix(err.Error(), indexInUse) {
			t.Errorf("%v = %v\n%s", command, err, out)
		}
	}
	runCLI(t, "--config", m.cfgPath, "offload", "docs", ".", "--dry-run")
}

// onFirstWrite runs do before it keeps the first bytes written to it.
type onFirstWrite struct {
	bytes.Buffer
	do   func()
	done bool
}

func (w *onFirstWrite) Write(p []byte) (int, error) {
	if !w.done {
		w.done = true
		w.do()
	}
	return w.Buffer.Write(p)
}

// TestOpenedBeforeAnInstallRefuses installs an index while the command warns
// about an undeclared folder, which is after it opened the index and before it
// takes a lock.
func TestOpenedBeforeAnInstallRefuses(t *testing.T) {
	for _, command := range [][]string{
		{"offload", "docs", "."},
		{"destination", "reset", "backup", "--yes"},
	} {
		t.Run(command[0], func(t *testing.T) {
			m, _, snapshot := syncedMachine(t)
			undeclared := writeCheckConfig(t, strings.Replace(string(readFile(t, m.cfgPath)), "[volumes.photos]", "[volumes.other]", 1))
			warnings := &onFirstWrite{do: func() {
				runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot)
			}}
			var out bytes.Buffer
			root := newRootCmd()
			root.SetOut(&out)
			root.SetErr(warnings)
			root.SetArgs(append([]string{"--config", undeclared}, command...))

			err := root.Execute()

			if err == nil || !strings.Contains(err.Error(), "the index was replaced, run the command again") {
				t.Errorf("%v = %v\n%s%s", command, err, out.String(), warnings.String())
			}
			if !warnings.done {
				t.Fatal("no warning, so no index was installed")
			}
			for _, rel := range []string{"a.txt", "sub/b.txt"} {
				readFile(t, filepath.Join(m.path("docs"), rel))
			}
			runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")
		})
	}
}

// TestResetRefusesBesideARunningCheck: a pass judges records it read earlier,
// and after a reset the next sync gives their ids to other files.
func TestResetRefusesBesideARunningCheck(t *testing.T) {
	m, db, _ := syncedMachine(t)
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	check, err := s.LockVerify("backup")
	if err != nil {
		t.Fatal(err)
	}
	reset := []string{"--config", m.cfgPath, "destination", "reset", "backup"}

	out, err := runAnyway(append(reset, "--yes"))
	want := `refusing to reset "backup": a check of this destination is running; wait until it has ended, or end its process, then run this command again`
	if err == nil || err.Error() != want {
		t.Errorf("reset beside a check = %v\n%s", err, out)
	}
	if counts, err := s.CountDestinationRecordedState(t.Context(), "backup"); err != nil || counts.RemotePaths != 4 {
		t.Errorf("records after the refusal: %+v, %v; want all 4 copies", counts, err)
	}
	runCLI(t, append(reset, "--dry-run")...)

	_ = check.Close()
	runCLI(t, append(reset, "--yes")...)
}

func TestOffloadsOfTwoFoldersWorkAtOnce(t *testing.T) {
	m, db, _ := syncedMachine(t)
	held := holdOffload(t, m.cfgPath, db)
	runCLI(t, "--config", m.cfgPath, "offload", "photos", ".")
	held.finish(t, 2)
}

// isLockFile picks the lock files, which stay beside an index.
func isLockFile(path string) bool { return strings.HasSuffix(path, ".lock") }

const heldOffloadOf = "SQUIRREL_TEST_HELD_OFFLOAD"

// TestHeldOffloadProcess is the other process of the test below: it holds an
// offload until it is killed.
func TestHeldOffloadProcess(t *testing.T) {
	cfgPath, db, ok := strings.Cut(os.Getenv(heldOffloadOf), "\n")
	if !ok {
		t.Skip("runs as a child of the index lock tests")
	}
	holdOffload(t, cfgPath, db)
	fmt.Println("ready")
	time.Sleep(time.Minute)
}

func TestAKilledOffloadBlocksNothing(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	helper := exec.Command(os.Args[0], "-test.run=^TestHeldOffloadProcess$")
	helper.Env = append(os.Environ(), heldOffloadOf+"="+m.cfgPath+"\n"+db)
	out, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = helper.Process.Kill(); _ = helper.Wait() })
	if lines := bufio.NewScanner(out); !lines.Scan() || lines.Text() != "ready" {
		t.Fatalf("helper said %q, %v", lines.Text(), lines.Err())
	}
	restore := []string{"--config", m.cfgPath, "db", "restore", snapshot}
	if _, err := runCLIExpectErr(t, restore...); !strings.HasSuffix(err.Error(), indexInUse) {
		t.Fatalf("db restore beside the process = %v", err)
	}

	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()

	runCLI(t, "--config", m.cfgPath, "offload", "photos", ".")
	runCLI(t, "--config", m.cfgPath, "destination", "reset", "backup", "--yes", "--forget-offloaded")
	runCLI(t, restore...)
}

func TestRestoreOfADamagedOrMissingIndex(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, db string){
		"damaged": func(t *testing.T, db string) { writeTestFile(t, db, "not a database") },
		"missing": func(t *testing.T, db string) {
			if err := os.Remove(db); err != nil {
				t.Fatal(err)
			}
		},
		"a link to nothing": func(t *testing.T, db string) {
			if err := os.Remove(db); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(db+".gone", db); err != nil {
				t.Skipf("no symlinks here: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, db, snapshot := syncedMachine(t)
			for _, suffix := range []string{"-wal", "-shm"} {
				_ = os.Remove(db + suffix)
			}
			damage(t, db)
			runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot, "--force")
			runCLI(t, "--config", m.cfgPath, "db", "check")
		})
	}
}
