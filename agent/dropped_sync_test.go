package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	squirrelsync "github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/syncproto"
)

const (
	droppedPath   = "docs/report.txt"
	firstVersion  = "first version"
	secondVersion = "second version, longer"
)

// droppedPair is a laptop that syncs one folder to a hub agent over HTTP,
// through a connection a test can lose once the hub has been asked to plan.
type droppedPair struct {
	hub, laptop       *store.Store
	hubVol, laptopVol *config.Volume
	live              *config.Live
	node              *config.Node
	agent             *Server
	lost              atomic.Bool
	// The connection goes with the reply to /plan or to an upload, or loses the
	// one call to /verify.
	dropAtPlan, dropAfterUpload, loseVerify atomic.Bool
	// before holds, per path of a call, what happens on the hub ahead of the
	// next such calls, one entry each.
	before map[string][]func()
}

func newDroppedPair(t *testing.T) *droppedPair {
	t.Helper()
	return newPairFrom(t, openNamedStore(t, "laptop"), &config.Volume{Name: "pics", Path: t.TempDir()}, "hub")
}

// newPairFrom is a sender that syncs its folder to a new agent named receiver.
func newPairFrom(t *testing.T, sender *store.Store, vol *config.Volume, receiver string) *droppedPair {
	t.Helper()
	p := &droppedPair{
		hub:       openNamedStore(t, receiver),
		laptop:    sender,
		hubVol:    &config.Volume{Name: vol.Name, Path: t.TempDir()},
		laptopVol: vol,
	}
	p.live = config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"pics": p.hubVol}})
	p.startAgent(t)
	ts := httptest.NewServer(p)
	t.Cleanup(ts.Close)
	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.node = &config.Node{Name: receiver, Endpoint: endpoint, Token: "test-token"}
	return p
}

func openNamedStore(t *testing.T, name string) *store.Store {
	t.Helper()
	s, err := store.OpenWithOptions(filepath.Join(t.TempDir(), name+".db"), store.OpenOptions{NodeName: name})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func (p *droppedPair) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	for prefix, queue := range p.before {
		if len(queue) > 0 && strings.HasPrefix(req.URL.Path, prefix) {
			p.before[prefix] = queue[1:]
			queue[0]()
		}
	}
	if p.lost.Load() {
		http.Error(w, "connection lost", http.StatusBadGateway)
		return
	}
	if req.URL.Path == "/v1/sync/verify" && p.loseVerify.CompareAndSwap(true, false) {
		http.Error(w, "connection lost", http.StatusBadGateway)
		return
	}
	if p.dropAtPlan.Load() && req.URL.Path == "/v1/sync/plan" ||
		p.dropAfterUpload.Load() && strings.HasPrefix(req.URL.Path, "/v1/sync/content/") {
		p.lost.Store(true)
	}
	p.agent.Handler().ServeHTTP(w, req)
}

func (p *droppedPair) startAgent(t *testing.T) {
	t.Helper()
	agent, err := New(Config{Listen: "127.0.0.1:0", Token: "test-token", Version: "test", Live: p.live}, p.hub)
	if err != nil {
		t.Fatal(err)
	}
	p.agent = agent
}

// freeFolderLocks does what the end of a killed agent's process does to its
// folder locks.
func (s *Server) freeFolderLocks() {
	for volumeID := range s.router.locks {
		s.router.releaseVolumeLock(volumeID)
	}
}

// restartAgent leaves what a killed hub agent leaves to the next one, which
// ends the orphaned run and removes its incoming folder as it starts.
func (p *droppedPair) restartAgent(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	p.agent.freeFolderLocks()
	if _, err := p.hub.AbortRunningRuns(ctx, "killed"); err != nil {
		t.Fatal(err)
	}
	p.startAgent(t)
	p.agent.removeLeftoverIncoming(ctx)
}

// edit gives the laptop's file new content and indexes it.
func (p *droppedPair) edit(t *testing.T, content string) {
	t.Helper()
	abs := filepath.Join(p.laptopVol.Path, droppedPath)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := index.Index(context.Background(), p.laptop, p.laptopVol.Path, index.Options{Name: p.laptopVol.Name})
	if err != nil || rep.Errors != 0 {
		t.Fatalf("index = (%+v, %v)", rep, err)
	}
}

func (p *droppedPair) push() (squirrelsync.Report, error) {
	return squirrelsync.SyncNode(context.Background(), p.laptop, p.laptopVol, p.node, squirrelsync.Options{})
}

func (p *droppedPair) send(t *testing.T, content string) squirrelsync.Report {
	t.Helper()
	p.edit(t, content)
	return p.pushOK(t)
}

func (p *droppedPair) pushOK(t *testing.T) squirrelsync.Report {
	t.Helper()
	rep, err := p.push()
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync = (%q, %v)", rep.Status, err)
	}
	return rep
}

// sendAndDrop syncs content over a connection that is lost with the reply to
// /plan, so the hub hears nothing more of this sync.
func (p *droppedPair) sendAndDrop(t *testing.T, content string) {
	t.Helper()
	p.edit(t, content)
	p.dropAtPlan.Store(true)
	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}
	p.dropAtPlan.Store(false)
	p.lost.Store(false)
}

func (p *droppedPair) hubHistory(t *testing.T) []store.FileRow {
	t.Helper()
	ctx := context.Background()
	v, err := p.hub.GetVolumeByName(ctx, p.hubVol.Name)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := p.hub.ListHistoryByPath(ctx, v.ID, droppedPath)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// liveOnHub returns the contents of the hub's live rows at the path.
func (p *droppedPair) liveOnHub(t *testing.T) (live [][]byte) {
	t.Helper()
	for _, row := range p.hubHistory(t) {
		if row.Status != store.StatusSuperseded {
			live = append(live, row.Blake3)
		}
	}
	return live
}

func (p *droppedPair) requireHubHolds(t *testing.T, content string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(p.hubVol.Path, droppedPath))
	if err != nil || string(got) != content {
		t.Errorf("the hub's file = (%q, %v), want %q", got, err, content)
	}
	sum := blake3.Sum256([]byte(content))
	if live := p.liveOnHub(t); len(live) != 1 || !bytesEqual(live[0], sum[:]) {
		t.Errorf("the hub lists %x as live, want the one version %x", live, sum)
	}
}

// requireInHistory asserts that some run moved content into the hub's history.
func (p *droppedPair) requireInHistory(t *testing.T, content string) {
	t.Helper()
	moved, err := filepath.Glob(filepath.Join(p.hubVol.Path, HistoryDirName, "run-*", droppedPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, abs := range moved {
		if got, err := os.ReadFile(abs); err == nil && string(got) == content {
			return
		}
	}
	t.Errorf("%q is in none of %v", content, moved)
}

// TestKilledSenderGoingBackSendsTheOldVersionAgain pins that a sync which dies
// after the hub moved the old version away leaves no record of it, so that a
// later sync of the old version puts the file back.
func TestKilledSenderGoingBackSendsTheOldVersionAgain(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.sendAndDrop(t, secondVersion)
	p.requireInHistory(t, firstVersion)

	p.send(t, firstVersion)
	p.requireHubHolds(t, firstVersion)
}

// TestKilledHubAgentLeavesNoRecordOfTheMovedVersion is the same for a hub agent
// killed between /plan and the upload.
func TestKilledHubAgentLeavesNoRecordOfTheMovedVersion(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.sendAndDrop(t, secondVersion)
	p.restartAgent(t)
	p.requireInHistory(t, firstVersion)

	p.send(t, firstVersion)
	p.requireHubHolds(t, firstVersion)
}

// TestKillBetweenTheRecordAndTheMove pins that a hub stopped with the old
// version still at its path, and no longer listed, keeps its bytes whatever
// comes next.
func TestKillBetweenTheRecordAndTheMove(t *testing.T) {
	stopped := func(t *testing.T) *droppedPair {
		t.Helper()
		p := newDroppedPair(t)
		p.send(t, firstVersion)
		p.sendAndDrop(t, secondVersion)
		p.restartAgent(t)
		moved, err := filepath.Glob(filepath.Join(p.hubVol.Path, HistoryDirName, "run-*", droppedPath))
		if err != nil || len(moved) != 1 {
			t.Fatalf("history = (%v, %v), want the one moved file", moved, err)
		}
		if err := os.Rename(moved[0], filepath.Join(p.hubVol.Path, droppedPath)); err != nil {
			t.Fatal(err)
		}
		if live := p.liveOnHub(t); len(live) != 0 {
			t.Fatalf("the hub lists %x as live before the move", live)
		}
		return p
	}
	t.Run("the laptop goes back", func(t *testing.T) {
		p := stopped(t)
		p.send(t, firstVersion)
		p.requireHubHolds(t, firstVersion)
		p.requireInHistory(t, firstVersion)
	})
	t.Run("the laptop sends the change again", func(t *testing.T) {
		p := stopped(t)
		p.send(t, secondVersion)
		p.requireHubHolds(t, secondVersion)
		p.requireInHistory(t, firstVersion)
	})
	t.Run("the hub indexes", func(t *testing.T) {
		p := stopped(t)
		if _, err := index.Index(context.Background(), p.hub, p.hubVol.Path, index.Options{Name: p.hubVol.Name}); err != nil {
			t.Fatal(err)
		}
		p.requireHubHolds(t, firstVersion)
		if rep := p.send(t, secondVersion); len(rep.NodeConflicts) != 0 {
			t.Errorf("the revived version conflicts: %+v", rep.NodeConflicts)
		}
		p.requireHubHolds(t, secondVersion)
	})
}

// planOne plans one file with the given content for sess.
func (f *preStageFixture) planOne(sess *peerSession, path, content string) (syncproto.PlanResponse, error) {
	return f.router.planSession(context.Background(), sess, []syncproto.IndexEntry{planEntry(path, content)})
}

func planEntry(path, content string) syncproto.IndexEntry {
	return syncproto.IndexEntry{Path: path, Blake3Hex: blakeHex([]byte(content)), SizeBytes: int64(len(content))}
}

// TestStoppedPlanStillReportsAnEditOnTheHub pins that a plan which stops while
// it works through the replaced files leaves an edit on the hub, not indexed
// yet, to be reported by the next one.
func TestStoppedPlanStillReportsAnEditOnTheHub(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, ctx, "doc.md", []byte(firstVersion))
	f.seedIndexedFile(t, ctx, "video.bin", []byte(firstVersion))
	if err := os.WriteFile(filepath.Join(f.vol.Path, "doc.md"), []byte("edited on the hub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, f.recvRun, store.RunStatusFailed, "ended by hand", 0); err != nil {
		t.Fatal(err)
	}
	entries := []syncproto.IndexEntry{planEntry("doc.md", secondVersion), planEntry("video.bin", secondVersion)}
	if _, err := f.router.planSession(ctx, f.newSession(), entries); err == nil {
		t.Fatal("the plan of an ended run went through")
	}

	plan, err := f.router.planSession(ctx, f.freshSession(t, syncproto.ProtocolVersionContested), entries)
	if err != nil || len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != "doc.md" {
		t.Errorf("conflicts = (%+v, %v), want the edited doc.md", plan.Conflicts, err)
	}
}

// refuseNewRows has the store refuse every new file row of the fixture's run,
// which stops a plan at the record of a conflict.
func (f *preStageFixture) refuseNewRows(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER no_new_rows BEFORE INSERT ON files
		WHEN NEW.first_seen_run_id = %d BEGIN SELECT RAISE(ABORT, 'no room'); END`, f.recvRun)); err != nil {
		t.Fatal(err)
	}
}

// TestStoppedConflictStaysFrozen pins what a conflict leaves when the plan
// stops after the freeze: the path is contested, no file that is gone is listed
// as live, and a sender that went back to the old version is told the truth.
func TestStoppedConflictStaysFrozen(t *testing.T) {
	ctx := context.Background()
	noRecord := func(t *testing.T, f *preStageFixture) { f.refuseNewRows(t) }
	cases := []struct {
		name            string
		stop            func(t *testing.T, f *preStageFixture)
		killed          bool
		goneBack, again string
	}{{
		name: "before the row is taken out",
		stop: func(t *testing.T, f *preStageFixture) {
			if err := f.store.FinishRun(ctx, f.recvRun, store.RunStatusFailed, "ended by hand", 0); err != nil {
				t.Fatal(err)
			}
		},
		goneBack: syncproto.DispositionAlreadyCorrect, again: syncproto.DispositionConflict,
	}, {
		name: "before the move", stop: noRecord, killed: true,
		goneBack: syncproto.DispositionContested, again: syncproto.DispositionTransfer,
	}, {
		name: "before the record", stop: noRecord,
		goneBack: syncproto.DispositionContested, again: syncproto.DispositionTransfer,
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPreStageFixture(t)
			f.seedLocalWrite(t, ctx, "doc.md", []byte(secondVersion))
			preserved := ConflictsDirName + "/run-" + strconv.FormatInt(f.recvRun, 10) + "/doc.md"
			tc.stop(t, f)
			if _, err := f.planOne(f.newSession(), "doc.md", "third version"); err == nil {
				t.Fatal("the plan went through")
			}
			if tc.killed {
				if err := os.Rename(filepath.Join(f.vol.Path, preserved), filepath.Join(f.vol.Path, "doc.md")); err != nil {
					t.Fatal(err)
				}
			}

			latch, err := f.store.GetContestedPath(ctx, f.volID, "doc.md")
			if err != nil {
				t.Errorf("doc.md is not contested: %v", err)
			}
			if at := latch.PreservedAtPath; at != "" {
				if got, err := os.ReadFile(filepath.Join(f.vol.Path, at)); string(got) != secondVersion {
					t.Errorf("the conflict names %q for the old version, which holds (%q, %v)", at, got, err)
				}
			}
			_, statErr := os.Stat(filepath.Join(f.vol.Path, "doc.md"))
			if _, err := f.store.GetByPath(ctx, f.volID, "doc.md"); errors.Is(statErr, os.ErrNotExist) && !store.IsNotFound(err) {
				t.Errorf("doc.md is gone and still listed (%v)", err)
			}
			// The old version goes first: its plan moves nothing.
			for _, next := range [][2]string{{secondVersion, tc.goneBack}, {"third version", tc.again}} {
				plan, err := f.planOne(f.freshSession(t, syncproto.ProtocolVersionContested), "doc.md", next[0])
				if err != nil || plan.Dispositions[0].Disposition != next[1] {
					t.Errorf("%q = (%+v, %v), want %s", next[0], plan.Dispositions, err, next[1])
				}
			}
		})
	}
}

// TestDriftedSupersedeStillRecordsTheConflict pins that a file which changed on
// the hub after it was indexed still ends as a recorded, contested conflict once
// its old row has left the live set.
func TestDriftedSupersedeStillRecordsTheConflict(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	indexed, edited, incoming := []byte("as indexed"), []byte("edited on the hub"), []byte("from the laptop")
	f.seedIndexedFile(t, ctx, "doc.md", indexed)
	if err := os.WriteFile(filepath.Join(f.vol.Path, "doc.md"), edited, 0o644); err != nil {
		t.Fatal(err)
	}

	plan, err := f.router.planSession(ctx, f.newSession(), []syncproto.IndexEntry{
		{Path: "doc.md", Blake3Hex: blakeHex(incoming), SizeBytes: int64(len(incoming))},
	})
	if err != nil || len(plan.Conflicts) != 1 {
		t.Fatalf("plan = (%+v, %v), want one conflict", plan.Conflicts, err)
	}

	if _, err := f.store.GetByPath(ctx, f.volID, "doc.md"); !store.IsNotFound(err) {
		t.Errorf("doc.md still has a live row (%v)", err)
	}
	preserved := plan.Conflicts[0].PreservedAtPath
	row, err := f.store.GetByPath(ctx, f.volID, preserved)
	sum := blake3.Sum256(edited)
	if err != nil || row.Status != store.StatusPresent || !bytesEqual(row.Blake3, sum[:]) {
		t.Fatalf("row of the preserved copy = (%+v, %v), want the edited bytes", row, err)
	}
	if row.OriginNodeID.Valid {
		t.Errorf("the edited bytes carry the origin of the indexed ones: %+v", row.OriginNodeID)
	}
	latch, err := f.store.GetContestedPath(ctx, f.volID, "doc.md")
	if err != nil || latch.PreservedAtPath != preserved || !bytesEqual(latch.PreservedBlake3, sum[:]) {
		t.Errorf("contested mark = (%+v, %v), want the edited bytes at %s", latch, err, preserved)
	}
}

// TestConflictIsRecordedAfterTheSenderLeaves pins that a file the hub has moved
// aside is recorded there although its sender has disconnected.
func TestConflictIsRecordedAfterTheSenderLeaves(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	local := []byte("written on the hub")
	f.seedLocalWrite(t, ctx, "doc.md", local)
	sess := f.newSession()
	entry := &sessionEntry{blake3: make([]byte, 32), disposition: syncproto.DispositionConflict}
	existing, err := f.store.GetByPath(ctx, f.volID, "doc.md")
	if err != nil {
		t.Fatal(err)
	}
	entry.priorRow = &existing
	sess.dispositions["doc.md"] = entry
	sess.conflictOrder = []string{"doc.md"}
	gone, leave := context.WithCancel(ctx)
	leave()

	if err := f.router.preStageConflicts(gone, sess, sess.dispositions); err != nil {
		t.Fatalf("preStageConflicts: %v", err)
	}

	if _, err := f.store.GetByPath(ctx, f.volID, "doc.md"); !store.IsNotFound(err) {
		t.Errorf("doc.md still has a live row (%v)", err)
	}
	preserved := ConflictsDirName + "/run-" + strconv.FormatInt(f.recvRun, 10) + "/doc.md"
	if _, err := f.store.GetByPath(ctx, f.volID, preserved); err != nil {
		t.Errorf("no row for the preserved copy: %v", err)
	}
}

// TestAMoveToTheHistoryIsListedAfterTheSenderLeaves pins that an old version the
// hub moves is listed in the history although its sender has disconnected.
func TestAMoveToTheHistoryIsListedAfterTheSenderLeaves(t *testing.T) {
	moves := map[string]func(ctx context.Context, f *preStageFixture, sess *peerSession, entry *sessionEntry) error{
		"replaced": func(ctx context.Context, f *preStageFixture, sess *peerSession, entry *sessionEntry) error {
			return f.router.preMoveSupersedes(ctx, sess, map[string]*sessionEntry{"doc.md": entry})
		},
		"in the way": func(ctx context.Context, f *preStageFixture, sess *peerSession, entry *sessionEntry) error {
			return f.router.moveAside(ctx, sess, "doc.md", entry)
		},
	}
	for name, move := range moves {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newPreStageFixture(t)
			f.seedIndexedFile(t, ctx, "doc.md", []byte(firstVersion))
			existing, err := f.store.GetByPath(ctx, f.volID, "doc.md")
			if err != nil {
				t.Fatal(err)
			}
			gone, leave := context.WithCancel(ctx)
			leave()

			entry := &sessionEntry{disposition: syncproto.DispositionSupersede, blake3: make([]byte, 32), priorRow: &existing}
			if err := move(gone, f, f.newSession(), entry); err != nil {
				t.Fatal(err)
			}

			if _, err := f.store.GetByPath(ctx, f.volID, "doc.md"); !store.IsNotFound(err) {
				t.Errorf("doc.md still has a live row (%v)", err)
			}
			row, err := f.store.GetByPath(ctx, f.volID, HistoryDirName+"/run-"+strconv.FormatInt(f.recvRun, 10)+"/doc.md")
			if err != nil || !bytesEqual(row.Blake3, existing.Blake3) {
				t.Errorf("the row in the history = (%+v, %v), want the old version", row, err)
			}
		})
	}
}

// TestEndedRunMovesNothing pins that /plan leaves the old version at its path
// for a run that has ended, as `squirrel runs fail` ends one.
func TestEndedRunMovesNothing(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, ctx, "doc.md", []byte(firstVersion))
	if err := f.store.FinishRun(ctx, f.recvRun, store.RunStatusFailed, "ended by hand", 0); err != nil {
		t.Fatal(err)
	}

	_, err := f.router.planSession(ctx, f.newSession(), []syncproto.IndexEntry{
		{Path: "doc.md", Blake3Hex: blakeHex([]byte(secondVersion)), SizeBytes: int64(len(secondVersion))},
	})
	if !errors.Is(err, store.ErrAlreadyFinished) {
		t.Errorf("planSession = %v, want ErrAlreadyFinished", err)
	}
	if got, err := os.ReadFile(filepath.Join(f.vol.Path, "doc.md")); err != nil || string(got) != firstVersion {
		t.Errorf("doc.md = (%q, %v), want it untouched", got, err)
	}
	if _, err := f.store.GetByPath(ctx, f.volID, "doc.md"); err != nil {
		t.Errorf("doc.md lost its row: %v", err)
	}
}
