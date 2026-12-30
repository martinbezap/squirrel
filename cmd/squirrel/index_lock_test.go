package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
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

const (
	indexOpen          = "another squirrel process has this index open: stop the agent, close the dashboard and the terminal interface, wait for or end any other command, then run this command again"
	indexBeingReplaced = "a db restore or a whole-computer restore replaces this index: wait until it has ended, then run this command again"
)

// heldOffload is an offload of the whole folder docs that stops at its first look at a
// destination, with its locks taken and nothing freed yet.
type heldOffload struct {
	index  *store.Store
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
		looks[name] = func(ctx context.Context, volume, probe string, files [][]store.Proof) ([]error, error) {
			once.Do(func() { close(looking); <-goOn })
			return look(ctx, volume, probe, files)
		}
	}
	h := &heldOffload{index: s, letGo: sync.OnceFunc(func() { close(goOn) }), done: make(chan struct{})}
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

// close closes the index the offload's process has open.
func (h *heldOffload) close(t *testing.T) {
	t.Helper()
	if err := h.index.Close(); err != nil {
		t.Fatal(err)
	}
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
	m = newMachine(t, "format = \"mirror\"\n", "docs", "photos")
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
	refusals := map[string][][]string{
		`refusing to reset "backup": an offload or another destination reset is running; wait until it has ended, or end its process, then run this command again`: {
			{"destination", "reset", "backup", "--yes"},
			{"destination", "reset", "backup", "--yes", "--forget-offloaded"},
		},
		indexOpen: {
			{"db", "restore", snapshot},
			{"db", "restore", snapshot, "--force"},
			{"restore", "--whole-computer", "--from", "backup", "--execute", "--yes"},
			{"restore", "--whole-computer", "--from", "backup", "--execute", "--yes", "--force"},
		},
	}
	before := readFile(t, db)

	for want, commands := range refusals {
		for _, command := range commands {
			out, err := runAnyway(append(config, command...))
			if err == nil || !strings.HasSuffix(err.Error(), want) {
				t.Errorf("%v = %v\n%s", command, err, out)
			}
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
	out, err := runAnyway(append(config, "db", "restore", snapshot, "--force"))
	if !errorEndsWith(err, indexOpen) {
		t.Errorf("db restore while the offload's process has the index open = %v\n%s", err, out)
	}
	held.close(t)
	runCLI(t, append(config, "db", "restore", snapshot, "--force")...)
}

func errorEndsWith(err error, want string) bool {
	return err != nil && strings.HasSuffix(err.Error(), want)
}

// TestRestoreRefusesBesideAnOpenIndex: an agent, a dashboard, a terminal
// interface and every command hold the index like the Store here does.
func TestRestoreRefusesBesideAnOpenIndex(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	open, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Close() }()
	config := []string{"--config", m.cfgPath}

	for _, command := range [][]string{
		{"db", "restore", snapshot},
		{"db", "restore", snapshot, "--force"},
		{"restore", "--whole-computer", "--from", "backup", "--execute", "--yes"},
		{"restore", "--whole-computer", "--from", "backup", "--execute", "--yes", "--force"},
	} {
		out, err := runAnyway(append(config, command...))
		if !errorEndsWith(err, indexOpen) {
			t.Errorf("%v = %v\n%s", command, err, out)
		}
	}

	if kept, _ := filepath.Glob(db + ".pre-restore-*"); len(kept) != 0 {
		t.Errorf("an index was installed: %v", kept)
	}
	runCLI(t, append(config, "status")...)
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	runCLI(t, append(config, "db", "restore", snapshot)...)
}

// TestNoCommandMakesAnIndexWhileOneIsInstalled takes the index away, as an
// install does between its two renames, and holds the lock as db restore does.
func TestNoCommandMakesAnIndexWhileOneIsInstalled(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	install, err := store.LockIndex(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = install.Close() }()
	if err := os.Rename(db, db+".aside"); err != nil {
		t.Fatal(err)
	}

	for _, command := range [][]string{
		{"status"},
		{"volumes"},
		{"query", "--duplicates"},
		{"db", "check"},
		{"index", "docs"},
		{"sync"},
		{"verify", "backup"},
		{"offload", "docs", "."},
		{"offload", "docs", ".", "--dry-run"},
		{"destination", "reset", "backup", "--yes"},
	} {
		out, err := runAnyway(append([]string{"--config", m.cfgPath}, command...))
		if !errorEndsWith(err, indexBeingReplaced) {
			t.Errorf("%v = %v\n%s", command, err, out)
		}
		if _, err := os.Stat(db); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%v made an index while another one is installed: %v", command, err)
		}
	}
	for _, command := range [][]string{
		{"db", "restore", snapshot},
		{"db", "restore", snapshot, "--force"},
	} {
		out, err := runAnyway(append([]string{"--config", m.cfgPath}, command...))
		if !errorEndsWith(err, indexOpen) {
			t.Errorf("%v = %v\n%s", command, err, out)
		}
	}
}

// TestResetWorksBesideAnOpenIndex: an agent or a dashboard holds the index open
// all the time.
func TestResetWorksBesideAnOpenIndex(t *testing.T) {
	m, db, _ := syncedMachine(t)
	open, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Close() }()

	runCLI(t, "--config", m.cfgPath, "destination", "reset", "backup", "--yes")
}

// TestResetRefusesBesideARunningSync: a mirror's push writes records of the
// destination while it works.
func TestResetRefusesBesideARunningSync(t *testing.T) {
	m, db, _ := syncedMachine(t)
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	push, err := s.LockSync("photos", "backup")
	if err != nil {
		t.Fatal(err)
	}
	reset := []string{"--config", m.cfgPath, "destination", "reset", "backup", "--yes"}

	out, err := runAnyway(reset)

	want := `refusing to reset "backup": a sync of volume "photos" to it is running (if it is the agent and the disk hung, restart the agent); wait until it has ended, or end its process, then run this command again`
	if err == nil || err.Error() != want {
		t.Errorf("reset beside a sync = %v\n%s", err, out)
	}
	if counts, err := s.CountDestinationRecordedState(t.Context(), "backup"); err != nil || counts.RemotePaths != 4 {
		t.Errorf("records after the refusal: %+v, %v; want all 4 copies", counts, err)
	}
	if err := push.Close(); err != nil {
		t.Fatal(err)
	}
	runCLI(t, reset...)
}

// TestResetKeepsOutAnOffloadOfAFolderAddedSinceItStarted: the folder is not
// among those the reset found, and the reset still clears its records.
func TestResetKeepsOutAnOffloadOfAFolderAddedSinceItStarted(t *testing.T) {
	m := newMachine(t, "format = \"mirror\"\n", "docs", "late")
	runCLI(t, "--config", m.cfgPath, "index", "docs")
	s, err := store.Open(filepath.Join(m.home, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	release, err := holdDestination(t.Context(), s, "backup")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	second := "an offload or another destination reset is running; wait until it has ended, or end its process, then run this command again"
	if _, err := holdDestination(t.Context(), s, "backup"); err == nil || err.Error() != second {
		t.Errorf("a second reset = %v", err)
	}
	runCLI(t, "--config", m.cfgPath, "index", "late")
	runCLI(t, "--config", m.cfgPath, "sync", "late", "--init")

	out, err := runAnyway([]string{"--config", m.cfgPath, "offload", "late", "."})

	want := "offload of late refused: a destination reset is running; wait until it has ended, or end its process, then run this command again"
	if err == nil || err.Error() != want {
		t.Errorf("offload beside a reset = %v\n%s", err, out)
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
		if !errorEndsWith(err, indexOpen) {
			t.Errorf("db restore --db %s = %v\n%s", path, err, out)
		}
	}
	held.finish(t, 2)
}

// TestRestoreThroughASymlinkReplacesTheFile: the link stays a link, and the
// old index is kept beside the file.
func TestRestoreThroughASymlinkReplacesTheFile(t *testing.T) {
	m, db, snapshot := syncedMachine(t)
	link := filepath.Join(m.root, "link.db")
	if err := os.Symlink(db, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}

	runCLI(t, "--config", m.cfgPath, "--db", link, "db", "restore", snapshot)

	wantLinkTo(t, link, db)
	if kept, _ := filepath.Glob(db + ".pre-restore-*"); len(kept) == 0 {
		t.Error("the old index is not beside the file")
	}
}

func wantLinkTo(t *testing.T, link, target string) {
	t.Helper()
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Errorf("%s links to %q, %v; want %q", link, got, err, target)
	}
	if info, err := os.Lstat(target); err != nil || !info.Mode().IsRegular() {
		t.Errorf("%s is not the index file: %v", target, err)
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
	want := `refusing to reset "backup": a check of this destination is running (if it is the agent and the disk hung, restart the agent); wait until it has ended, or end its process, then run this command again`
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
	if _, err := runCLIExpectErr(t, restore...); !errorEndsWith(err, indexOpen) {
		t.Fatalf("db restore beside the process = %v", err)
	}

	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()

	runCLI(t, "--config", m.cfgPath, "offload", "photos", ".")
	runCLI(t, "--config", m.cfgPath, "destination", "reset", "backup", "--yes", "--forget-offloaded")
	runCLI(t, append(restore, "--force")...)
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
			target, linked := os.Readlink(db)
			runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot, "--force")
			runCLI(t, "--config", m.cfgPath, "db", "check")
			if linked == nil {
				wantLinkTo(t, db, target)
			}
		})
	}
}
