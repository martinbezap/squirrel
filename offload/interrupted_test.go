package offload

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// cancelledOnceGone reads as cancelled from the moment path has left the disk,
// as a context does when Ctrl-C lands right then.
type cancelledOnceGone struct {
	context.Context
	path string
}

func (c cancelledOnceGone) Err() error {
	if _, err := os.Lstat(c.path); errors.Is(err, fs.ErrNotExist) {
		return context.Canceled
	}
	return nil
}

func (c cancelledOnceGone) Done() <-chan struct{} {
	if c.Err() == nil {
		return nil
	}
	done := make(chan struct{})
	close(done)
	return done
}

// mirrored is the files a, b and c, indexed and pushed to a native mirror that
// offload requires.
type mirrored struct {
	s    *store.Store
	root string
	dest *config.Destination
	opts Options
}

func newMirrored(t *testing.T) mirrored {
	t.Helper()
	m := mirrored{s: setupStore(t), root: t.TempDir()}
	for _, name := range []string{"a", "b", "c"} {
		writeFile(t, filepath.Join(m.root, name), "bytes of "+name)
	}
	indexVolume(t, m.s, m.root)
	m.dest = pushNativeMirror(t, m.s, m.root, t.TempDir())
	m.opts = Options{Name: volName, Paths: []string{"."}, Require: []string{"usb"},
		RequireDests: map[string]*config.Destination{"usb": m.dest}}
	return m
}

func (m mirrored) restoreInPlace(t *testing.T) {
	t.Helper()
	rep, err := sync.Restore(context.Background(), m.s, &config.Volume{Name: volName, Path: m.root}, m.dest, sync.RestoreOptions{InPlace: true})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("restore: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}
}

func (m mirrored) status(t *testing.T, rel string) string {
	t.Helper()
	return rowAt(t, m.s, testVolume(t, m.s).ID, rel).Status
}

func mustHold(t *testing.T, path, content string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, content)
	}
}

// triggerOn runs statement in the database of s, on a connection of its own.
func triggerOn(t *testing.T, s *store.Store, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

// offloadWithLastCheck offloads every file of root, which t1 covers, under ctx,
// and calls lastCheck while the gate judges a file for the last time.
func offloadWithLastCheck(ctx context.Context, t *testing.T, s *store.Store, root string, lastCheck func(rel string)) (Report, error) {
	t.Helper()
	v := testVolume(t, s)
	g, err := loadGate(ctx, s, v.ID, []string{"t1"}, nil, nil, time.Now().UnixNano(), 0)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.LoadVolumeIndex(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	candidates, _ := selectCandidates(rows, []string{"."}, 0, time.Now())
	paths := map[int64]string{}
	for _, row := range candidates {
		paths[row.ContentID] = row.Path
	}
	checks, introductionRun := map[int64]int{}, g.introductionRun
	g.introductionRun = func(ctx context.Context, contentID int64) (int64, error) {
		if checks[contentID]++; checks[contentID] == 2 {
			lastCheck(paths[contentID])
		}
		return introductionRun(ctx, contentID)
	}
	runID, err := beginRun(ctx, s, v.ID, volName)
	if err != nil {
		t.Fatal(err)
	}
	var report Report
	a := &asker{gate: g, volume: volName, machines: holdsAll("t1"), silent: map[string]Failure{}}
	err = offloadFiles(ctx, s, a, root, runID, candidates, &report)
	return report, err
}

// TestInterruptedOffloadRecordsEveryFileItDeleted: Ctrl-C lands as a file
// leaves the disk. Every file is then on disk or recorded offloaded, and restore
// brings the deleted one back.
func TestInterruptedOffloadRecordsEveryFileItDeleted(t *testing.T) {
	m := newMirrored(t)
	ctx := cancelledOnceGone{context.Background(), filepath.Join(m.root, "a")}

	rep, err := Offload(ctx, m.s, m.root, m.opts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the interrupt", err)
	}
	oneResult(t, rep, "a", OutcomeOffloaded)
	mustBeGone(t, filepath.Join(m.root, "a"))
	if got := m.status(t, "a"); got != store.StatusOffloaded {
		t.Fatalf("a is %q, want offloaded", got)
	}
	for _, name := range []string{"b", "c"} {
		mustExist(t, filepath.Join(m.root, name))
		if got := m.status(t, name); got != store.StatusPresent {
			t.Fatalf("%s is %q, want present", name, got)
		}
	}

	m.restoreInPlace(t)
	mustHold(t, filepath.Join(m.root, "a"), "bytes of a")
}

// TestInterruptedOffloadFinishesTheFileInHand: Ctrl-C lands while a file is
// judged for the last time. That file is deleted and recorded, and the offload
// stops before the next.
func TestInterruptedOffloadFinishesTheFileInHand(t *testing.T) {
	s, root := pushedToT1(t, "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rep, err := offloadWithLastCheck(ctx, t, s, root, func(string) { cancel() })
	if !errors.Is(err, context.Canceled) || errors.Is(err, errStopped) {
		t.Errorf("err = %v, want the interrupt alone", err)
	}
	oneResult(t, rep, "a", OutcomeOffloaded)
	mustBeGone(t, filepath.Join(root, "a"))
	mustExist(t, filepath.Join(root, "b"))
	v := testVolume(t, s)
	if a, b := rowAt(t, s, v.ID, "a").Status, rowAt(t, s, v.ID, "b").Status; a != store.StatusOffloaded || b != store.StatusPresent {
		t.Errorf("a is %q and b is %q, want offloaded and present", a, b)
	}
}

// TestOffloadKeepsFileItCannotRecord: a file stays when the database refuses to
// record it offloaded, and the offload stops.
func TestOffloadKeepsFileItCannotRecord(t *testing.T) {
	s, root := pushedToT1(t, "a", "b")
	triggerOn(t, s, `CREATE TRIGGER refuse_the_record BEFORE UPDATE OF status ON files WHEN new.status = 'offloaded'
		BEGIN SELECT RAISE(ABORT, 'no record today'); END`)

	rep, err := Offload(context.Background(), s, root, requireT1(holdsAll("t1")))
	if !errors.Is(err, errStopped) {
		t.Errorf("err = %v, want the offload stopped", err)
	}
	if len(rep.Results) != 0 {
		t.Errorf("results = %+v, want none", rep.Results)
	}
	mustExist(t, filepath.Join(root, "a"))
	mustExist(t, filepath.Join(root, "b"))
}

// TestOffloadKeepsFileOfARunEndedRightBeforeTheDeletion: an agent that starts
// while the file is judged for the last time ends the run, and the file stays.
func TestOffloadKeepsFileOfARunEndedRightBeforeTheDeletion(t *testing.T) {
	s, root := pushedToT1(t, "a", "b")

	rep, err := offloadWithLastCheck(context.Background(), t, s, root, func(string) {
		if _, err := s.AbortRunningRuns(context.Background(), "the agent started"); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errStopped) || !strings.Contains(err.Error(), "was ended from outside") {
		t.Errorf("err = %v, want the offload stopped by the ended run", err)
	}
	if len(rep.Results) != 0 {
		t.Errorf("results = %+v, want none", rep.Results)
	}
	mustExist(t, filepath.Join(root, "a"))
	mustExist(t, filepath.Join(root, "b"))
}

// TestOffloadTakesTheRecordBack: a file that stays after it was recorded
// offloaded gets its row back as it was, so it is still offloadable.
func TestOffloadTakesTheRecordBack(t *testing.T) {
	cases := map[string]struct {
		change  func(t *testing.T, root string)
		outcome Outcome
	}{
		"replaced": {
			change: func(t *testing.T, root string) {
				writeFile(t, filepath.Join(root, "new"), "another file")
				if err := os.Rename(filepath.Join(root, "new"), filepath.Join(root, "dir", "a")); err != nil {
					t.Fatal(err)
				}
			},
			outcome: OutcomeDrift,
		},
		"rewritten in place": {
			change: func(t *testing.T, root string) {
				writeFile(t, filepath.Join(root, "dir", "a"), "new work at the same inode")
			},
			outcome: OutcomeDrift,
		},
		"can't be deleted": {
			change: func(t *testing.T, root string) {
				skipIfRoot(t)
				dir := filepath.Join(root, "dir")
				if err := os.Chmod(dir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			},
			outcome: OutcomeError,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s, root := pushedToT1(t, "dir/a")
			before := rowAt(t, s, testVolume(t, s).ID, "dir/a")

			rep, err := offloadWithLastCheck(context.Background(), t, s, root, func(string) { c.change(t, root) })
			if err != nil {
				t.Fatal(err)
			}
			oneResult(t, rep, "dir/a", c.outcome)
			mustExist(t, filepath.Join(root, "dir", "a"))
			after := rowAt(t, s, before.VolumeID, "dir/a")
			if after.Status != store.StatusPresent || after.LastSeenRunID != before.LastSeenRunID || after.StatusChangedRunID != before.StatusChangedRunID {
				t.Errorf("row = %+v, want %+v", after, before)
			}
		})
	}
}

// TestOffloadSaysWhenTheRecordStays: when the file stays and its row can't be
// put back, the file's result says that the index records it offloaded.
func TestOffloadSaysWhenTheRecordStays(t *testing.T) {
	skipIfRoot(t)
	s, root := pushedToT1(t, "dir/a")
	triggerOn(t, s, `CREATE TRIGGER keep_the_record BEFORE UPDATE OF status ON files WHEN old.status = 'offloaded'
		BEGIN SELECT RAISE(ABORT, 'no way back'); END`)
	dir := filepath.Join(root, "dir")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	rep, err := Offload(context.Background(), s, root, requireT1(holdsAll("t1")))
	if err != nil {
		t.Fatal(err)
	}
	res := oneResult(t, rep, "dir/a", OutcomeError)
	for _, want := range []string{"remove", "still records it offloaded", "no way back"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail = %q, want %q in it", res.Detail, want)
		}
	}
}

// TestOffloadKilledBeforeTheDeletion: a process that dies after it recorded a
// file offloaded leaves the file on disk and its run open. Restore keeps what is
// there, the next index records the file present, and a later offload frees it.
func TestOffloadKilledBeforeTheDeletion(t *testing.T) {
	for name, edit := range map[string]string{"unchanged": "bytes of a", "edited since": "new work"} {
		t.Run(name, func(t *testing.T) {
			m := newMirrored(t)
			ctx := context.Background()
			v := testVolume(t, m.s)
			runID, _, err := m.s.BeginOffloadRunIfClear(ctx, v.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.s.MarkOffloaded(ctx, v.ID, "a", rowAt(t, m.s, v.ID, "a").ContentID, runID); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(m.root, "a"), edit)

			m.restoreInPlace(t)
			kept, err := filepath.Glob(filepath.Join(m.root, sync.RestoreHistoryDirName, "run-*", "a"))
			if err != nil {
				t.Fatal(err)
			}
			if edit == "bytes of a" {
				mustHold(t, filepath.Join(m.root, "a"), edit)
			} else if len(kept) != 1 {
				t.Fatalf("kept = %v, want the edited file in the restore history", kept)
			} else {
				mustHold(t, kept[0], edit)
				mustHold(t, filepath.Join(m.root, "a"), "bytes of a")
			}

			if _, err := m.s.AbortRunningRuns(ctx, "the agent started"); err != nil {
				t.Fatal(err)
			}
			indexVolume(t, m.s, m.root)
			if got := m.status(t, "a"); got != store.StatusPresent {
				t.Fatalf("a is %q after index, want present", got)
			}
			pushNativeMirror(t, m.s, m.root, m.dest.Root)
			rep, err := Offload(ctx, m.s, m.root, m.opts)
			if err != nil {
				t.Fatal(err)
			}
			oneResult(t, rep, "a", OutcomeOffloaded)
			mustBeGone(t, filepath.Join(m.root, "a"))
		})
	}
}
