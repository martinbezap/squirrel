package offload

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
}

func newHeldFixture(t *testing.T) *heldFixture {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha")
	s := setupStore(t)
	indexVolume(t, s, root)
	return &heldFixture{t: t, s: s, root: root, vol: testVolume(t, s)}
}

// write puts content at name, indexes the volume and returns the run.
func (f *heldFixture) write(name, content string) int64 {
	f.t.Helper()
	writeFile(f.t, filepath.Join(f.root, name), content)
	return indexVolume(f.t, f.s, f.root).RunID
}

// cover records a push to target with a vector reaching run.
func (f *heldFixture) cover(target string, run int64) {
	f.t.Helper()
	seedVector(f.t, f.s, f.vol.ID, target, selfNode(f.t, f.s).ID, run)
}

// pull records evidence about a target this node never pushes to.
func (f *heldFixture) pull(target string, run int64) {
	f.t.Helper()
	self := selfNode(f.t, f.s)
	seedVerifiedComponent(f.t, f.s, f.vol.ID, target, self.ID, run)
	seedRelayedFreshness(f.t, f.s, f.vol.ID, target, self.ID, run)
}

func (f *heldFixture) introducedAt(name string) int64 {
	f.t.Helper()
	return rowAt(f.t, f.s, f.vol.ID, name).FirstSeenRunID
}

// offload frees name, on a gate that checks "gone" and the targets in also.
func (f *heldFixture) offload(name string, also ...string) {
	f.t.Helper()
	f.cover("gone", indexVolume(f.t, f.s, f.root).RunID)
	rep, err := Offload(context.Background(), f.s, f.root, Options{Name: volName, Paths: []string{name}, Require: append([]string{"gone"}, also...)})
	if err != nil {
		f.t.Fatalf("Offload: %v", err)
	}
	oneResult(f.t, rep, name, OutcomeOffloaded)
}

// freeWithoutALine offloads a.txt on a run that records no checked targets and
// returns that run.
func (f *heldFixture) freeWithoutALine() int64 {
	f.t.Helper()
	ctx := context.Background()
	runID, blocker, err := f.s.BeginOffloadRunIfClear(ctx, f.vol.ID)
	if err != nil || blocker != nil {
		f.t.Fatalf("BeginOffloadRunIfClear: err=%v blocker=%+v", err, blocker)
	}
	if err := f.s.MarkOffloaded(ctx, f.vol.ID, "a.txt", rowAt(f.t, f.s, f.vol.ID, "a.txt").ContentID, runID); err != nil {
		f.t.Fatalf("MarkOffloaded: %v", err)
	}
	if err := f.s.FinishRun(ctx, runID, store.RunStatusSuccess, "", 1); err != nil {
		f.t.Fatalf("FinishRun: %v", err)
	}
	return runID
}

func (f *heldFixture) unheld(require []string, dests ...string) []string {
	f.t.Helper()
	configured := map[string]*config.Destination{"gone": {Name: "gone", Type: "local"}}
	for _, name := range dests {
		configured[name] = &config.Destination{Name: name, Type: "local"}
	}
	rows, err := Unheld(context.Background(), f.s, UnheldOptions{
		VolumeID: f.vol.ID, Require: require, Destinations: configured, Without: "gone",
	})
	if err != nil {
		f.t.Fatalf("Unheld: %v", err)
	}
	var paths []string
	for _, r := range rows {
		paths = append(paths, r.Path)
	}
	return paths
}

func (f *heldFixture) want(held bool, require []string, dests ...string) {
	f.t.Helper()
	var want []string
	if !held {
		want = []string{"a.txt"}
	}
	if got := f.unheld(require, dests...); !slices.Equal(got, want) {
		f.t.Fatalf("Unheld = %v, want %v", got, want)
	}
}

func TestUnheldTargetTheOffloadChecked(t *testing.T) {
	t.Run("peer", func(t *testing.T) {
		f := newHeldFixture(t)
		f.cover("peer", f.introducedAt("a.txt"))
		f.offload("a.txt", "peer")
		f.want(true, []string{"peer"})
	})
	t.Run("only a peer reaches it", func(t *testing.T) {
		f := newHeldFixture(t)
		f.pull("offsite", f.introducedAt("a.txt"))
		f.offload("a.txt", "offsite")
		f.want(true, []string{"offsite"})
	})
}

// The push after the edit back reaches no higher run than the one before it,
// so the vector stays where the other content put it.
func TestUnheldPeerAfterAFileWasEditedAndEditedBack(t *testing.T) {
	f := newHeldFixture(t)
	f.cover("peer", f.write("a.txt", "bravo"))
	f.write("a.txt", "alpha")
	recordPush(t, f.s, f.vol.ID, "peer")
	f.offload("a.txt", "peer")
	f.want(true, []string{"peer"})
}

func TestUnheldTargetRequiredOnlySinceTheOffload(t *testing.T) {
	f := newHeldFixture(t)
	f.cover("peer", f.introducedAt("a.txt"))
	f.pull("offsite", f.introducedAt("a.txt"))
	f.offload("a.txt")
	f.want(false, []string{"peer", "offsite"})
}

// Each file goes by the run that freed it.
func TestUnheldGoesByTheRunThatFreedTheFile(t *testing.T) {
	f := newHeldFixture(t)
	f.cover("peer", f.write("b.txt", "bravo"))
	f.offload("a.txt", "peer")
	f.offload("b.txt")
	if got := f.unheld([]string{"peer"}); !slices.Equal(got, []string{"b.txt"}) {
		t.Fatalf("Unheld = %v, want b.txt alone", got)
	}
}

func TestUnheldTargetNeedsAReadableLine(t *testing.T) {
	for name, c := range map[string]struct {
		note string
		held bool
	}{
		"readable":   {note: `["peer"]`, held: true},
		"no line":    {},
		"unreadable": {note: `["peer",7]`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHeldFixture(t)
			f.cover("peer", f.introducedAt("a.txt"))
			runID := f.freeWithoutALine()
			if c.note != "" {
				line := store.RunAuditEntry{RunID: runID, Transition: store.TransitionOffloadTargets, Note: c.note}
				if err := f.s.AppendRunAudit(context.Background(), line); err != nil {
					t.Fatalf("AppendRunAudit: %v", err)
				}
			}
			f.want(c.held, []string{"peer"})
		})
	}
}

func TestUnheldTargetWithRevokedEvidence(t *testing.T) {
	f := newHeldFixture(t)
	ctx := context.Background()
	peer, err := f.s.GetOrCreatePeerNode(ctx, "relay", "https://relay.invalid", false)
	if err != nil {
		t.Fatalf("GetOrCreatePeerNode: %v", err)
	}
	self, run := selfNode(t, f.s), f.introducedAt("a.txt")
	if err := f.s.UpsertDestinationRunIDPulled(ctx, f.vol.ID, "offsite", self.ID, run, store.VerifyMethodPeer, peer.ID, store.NowNs(), false); err != nil {
		t.Fatalf("UpsertDestinationRunIDPulled: %v", err)
	}
	seedRelayedFreshness(t, f.s, f.vol.ID, "offsite", self.ID, run)
	f.offload("a.txt", "offsite")
	f.want(true, []string{"offsite"})
	if _, err := f.s.RevokeDestinationRunIDsFromSource(ctx, peer.ID); err != nil {
		t.Fatalf("RevokeDestinationRunIDsFromSource: %v", err)
	}
	f.want(false, []string{"offsite"})
}

func TestUnheldSameContentStillPresent(t *testing.T) {
	f := newHeldFixture(t)
	f.offload("a.txt")
	f.want(false, nil)
	f.write("copy.txt", "alpha")
	f.want(true, nil)
}

func TestUnheldOtherDestinationNeedsAVerifiedRecord(t *testing.T) {
	f := newHeldFixture(t)
	f.offload("a.txt")
	row := rowAt(t, f.s, f.vol.ID, "a.txt")
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "gone", true)
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "unproven", false)
	f.want(false, []string{"gone"}, "unproven")
	insertObject(t, f.s, row.ContentID, row.FirstSeenRunID, "proven", true)
	f.want(true, nil, "unproven", "proven")
}

func TestUnheldLeavesPresentAndMissingRowsOut(t *testing.T) {
	f := newHeldFixture(t)
	if err := os.Remove(filepath.Join(f.root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	indexVolume(t, f.s, f.root)
	f.write("b.txt", "bravo")
	if got := f.unheld(nil); got != nil {
		t.Fatalf("Unheld = %v, want none", got)
	}
}

// rawDB is a second connection to the fixture's index.
func (f *heldFixture) rawDB() *sql.DB {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.s.Path())
	if err != nil {
		f.t.Fatalf("sql.Open: %v", err)
	}
	f.t.Cleanup(func() { _ = db.Close() })
	return db
}

// The line is written before the first file goes: a run that can't write it
// fails and frees nothing.
func TestOffloadThatCannotRecordItsTargetsFreesNothing(t *testing.T) {
	f := newHeldFixture(t)
	run := f.write("b.txt", "bravo")
	f.cover("gone", run)
	if _, err := f.rawDB().Exec(`CREATE TRIGGER refuse_targets BEFORE INSERT ON runs_audit
		WHEN NEW.transition = 'offload-targets' BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	rep, err := Offload(context.Background(), f.s, f.root, Options{Name: volName, Paths: []string{"."}, Require: []string{"gone"}})
	if err == nil || !strings.Contains(err.Error(), "refused by the test") {
		t.Fatalf("Offload error = %v, want the refused write", err)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		mustExist(t, filepath.Join(f.root, name))
		if status := rowAt(t, f.s, f.vol.ID, name).Status; status != store.StatusPresent {
			t.Fatalf("%s status = %q, want present", name, status)
		}
	}
	if got, err := f.s.GetRun(context.Background(), rep.RunID); err != nil || got.Status != store.RunStatusFailed {
		t.Fatalf("offload run = %+v, %v, want failed", got, err)
	}
}

func TestOffloadRecordsTheTargetsItChecked(t *testing.T) {
	f := newHeldFixture(t)
	f.cover("peer", f.introducedAt("a.txt"))
	f.offload("a.txt", "peer")

	audit, err := f.s.ListRunAudit(context.Background(), rowAt(t, f.s, f.vol.ID, "a.txt").StatusChangedRunID.Int64)
	if err != nil {
		t.Fatalf("ListRunAudit: %v", err)
	}
	var notes []string
	for _, a := range audit {
		if a.Transition == store.TransitionOffloadTargets {
			notes = append(notes, a.Note.String)
		}
	}
	if !slices.Equal(notes, []string{`["gone","peer"]`}) {
		t.Fatalf("target lines = %q, want one naming gone and peer", notes)
	}

	f.cover("gone", f.write("b.txt", "bravo"))
	lines := func() (n int) {
		if err := f.rawDB().QueryRow(`SELECT COUNT(*) FROM runs_audit`).Scan(&n); err != nil {
			t.Fatalf("count runs_audit: %v", err)
		}
		return n
	}
	before := lines()
	if _, err := Offload(context.Background(), f.s, f.root, Options{Name: volName, Paths: []string{"b.txt"}, Require: []string{"gone"}, DryRun: true}); err != nil {
		t.Fatalf("Offload --dry-run: %v", err)
	}
	if after := lines(); after != before {
		t.Fatalf("a dry run wrote %d audit line(s)", after-before)
	}
}
