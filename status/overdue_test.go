package status

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

const completeCheck = "objects=1 verified=1 unchecked=0 paths=0"

// freedFixture is an indexed volume "docs" with a.txt freed.
type freedFixture struct {
	t       *testing.T
	s       *store.Store
	root    string
	volID   int64
	freed   int64
	indexed int64
}

func newFreedFixture(t *testing.T) freedFixture {
	t.Helper()
	ctx := context.Background()
	f := freedFixture{t: t, s: setupStore(t)}
	root, idx := indexTree(t, f.s, "docs")
	v, err := f.s.GetVolumeByName(ctx, "docs")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	f.root, f.volID, f.indexed = root, v.ID, idx.RunID
	f.freed = f.free(v.ID, "a.txt")
	return f
}

// free records the file as offloaded and returns its content.
func (f freedFixture) free(volID int64, path string) int64 {
	f.t.Helper()
	ctx := context.Background()
	rows, err := f.s.LoadVolumeIndex(ctx, volID)
	if err != nil {
		f.t.Fatalf("LoadVolumeIndex: %v", err)
	}
	run, _, err := f.s.BeginOffloadRunIfClear(ctx, volID)
	if err != nil {
		f.t.Fatalf("BeginOffloadRunIfClear: %v", err)
	}
	if err := f.s.MarkOffloaded(ctx, volID, path, rows[path].ContentID, run); err != nil {
		f.t.Fatalf("MarkOffloaded: %v", err)
	}
	if err := f.s.FinishRun(ctx, run, store.RunStatusSuccess, "", 1); err != nil {
		f.t.Fatalf("FinishRun: %v", err)
	}
	return rows[path].ContentID
}

func (f freedFixture) holdsObject(dest string) {
	f.t.Helper()
	if err := f.s.InsertRemoteObject(context.Background(), store.RemoteObject{
		ContentID: f.freed, Destination: dest, UploadedRunID: f.indexed,
	}); err != nil {
		f.t.Fatalf("InsertRemoteObject: %v", err)
	}
}

func (f freedFixture) synced(ago time.Duration) {
	f.t.Helper()
	f.syncRun(f.volID, "disk", store.RunStatusSuccess, ago)
}

func (f freedFixture) syncRun(volID int64, dest, status string, ago time.Duration) {
	f.t.Helper()
	ctx := context.Background()
	id, err := f.s.BeginRun(ctx, store.RunKindSync, volID, dest)
	if err != nil {
		f.t.Fatalf("BeginRun: %v", err)
	}
	if err := f.s.FinishRun(ctx, id, status, "", 3); err != nil {
		f.t.Fatalf("FinishRun: %v", err)
	}
	f.backdate(id, ago)
}

// verifyPass records a verify pass that ran ago, left running when status is
// empty.
func (f freedFixture) verifyPass(status, counts string, ago time.Duration) {
	f.t.Helper()
	ctx := context.Background()
	id, err := f.s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		f.t.Fatalf("BeginRemoteVerifyRun: %v", err)
	}
	if err := f.s.AppendRunAudit(ctx, store.RunAuditEntry{
		RunID: id, Transition: store.TransitionVerifyDestination, Note: "destination=disk " + counts,
	}); err != nil {
		f.t.Fatalf("AppendRunAudit: %v", err)
	}
	if status != "" {
		if err := f.s.FinishRun(ctx, id, status, "boom", 1); err != nil {
			f.t.Fatalf("FinishRun: %v", err)
		}
	}
	f.backdate(id, ago)
}

func (f freedFixture) checked(ago time.Duration) {
	f.t.Helper()
	f.verifyPass(store.RunStatusSuccess, completeCheck, ago)
}

func (f freedFixture) backdate(runID int64, ago time.Duration) {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.s.Path())
	if err != nil {
		f.t.Fatalf("open: %v", err)
	}
	defer db.Close()
	at := time.Now().Add(-ago).UnixNano()
	if _, err := db.Exec(`UPDATE runs SET started_at_ns = ?, ended_at_ns = ? WHERE id = ?`, at, at, runID); err != nil {
		f.t.Fatalf("backdate run %d: %v", runID, err)
	}
}

// cfg is the volume with "disk" in sync_to and offload_requires, without a
// sync_every, so a sync of any age is on time.
func (f freedFixture) cfg() *config.Config {
	cfg := cfgFor("docs", f.root, []string{"disk"}, []string{"disk"}, []string{"disk"}, nil)
	cfg.Volumes["docs"].SyncEvery = 0
	return cfg
}

func (f freedFixture) report(cfg *config.Config) Report {
	f.t.Helper()
	rep, err := Build(context.Background(), f.s, cfg)
	if err != nil {
		f.t.Fatalf("Build: %v", err)
	}
	return rep
}

func failureLines(v VolumeStatus) string {
	var lines []string
	for _, failure := range v.VerifyFailures {
		lines = append(lines, VerifyFailureLabel(failure))
	}
	return strings.Join(lines, "\n")
}

const (
	neverLine  = "disk: holds offloaded files and has had no successful check yet: run `squirrel verify disk`"
	line31Days = "disk: holds offloaded files, last successful check 31d ago: run `squirrel verify disk`"
)

func TestBuildOverdueCheck(t *testing.T) {
	cases := []struct {
		name string
		make func(f freedFixture)
		want string
	}{
		{"never checked, 31 days after the first sync", func(f freedFixture) { f.synced(31 * day) }, neverLine},
		{"never checked, 29 days after the first sync", func(f freedFixture) { f.synced(29 * day) }, ""},
		{"checked 31 days ago", func(f freedFixture) {
			f.synced(100 * day)
			f.checked(31 * day)
		}, line31Days},
		{"checked 29 days ago", func(f freedFixture) {
			f.synced(100 * day)
			f.checked(29 * day)
		}, ""},
		{"first sync newer than the check, within the limit", func(f freedFixture) {
			f.checked(100 * day)
			f.synced(29 * day)
		}, ""},
		{"first sync newer than the check, over the limit", func(f freedFixture) {
			f.checked(100 * day)
			f.synced(31 * day)
		}, "disk: holds offloaded files, last successful check 100d ago: run `squirrel verify disk`"},
		{"a later sync leaves the first one counting", func(f freedFixture) {
			f.synced(31 * day)
			f.synced(day)
		}, neverLine},
		{"checked while the clock was two years ahead", func(f freedFixture) {
			f.synced(100 * day)
			f.checked(-730 * day)
		}, "disk: holds offloaded files, last successful check 0s ago: run `squirrel verify disk`"},
		{"synced while the clock was two years ahead", func(f freedFixture) { f.synced(-730 * day) }, neverLine},
		{"checked again since the clock was ahead", func(f freedFixture) {
			f.synced(-730 * day)
			f.checked(-730 * day)
			f.checked(0)
		}, ""},
		{"checked while the clock was minutes ahead", func(f freedFixture) {
			f.synced(100 * day)
			f.checked(-10 * time.Minute)
		}, ""},
		{"no successful sync", func(f freedFixture) {
			f.syncRun(f.volID, "disk", store.RunStatusFailed, 31*day)
		}, ""},
		{"a running pass", func(f freedFixture) {
			f.synced(31 * day)
			f.verifyPass("", completeCheck, day)
		}, neverLine},
		{"a pass that left something unchecked", func(f freedFixture) {
			f.synced(31 * day)
			f.verifyPass(store.RunStatusSuccess, "objects=2 verified=1 unchecked=1", day)
		}, neverLine},
		{"a complete pass before an incomplete one", func(f freedFixture) {
			f.synced(100 * day)
			f.checked(31 * day)
			f.verifyPass(store.RunStatusSuccess, "objects=2 verified=1 unchecked=1", day)
		}, line31Days},
		{"a check before the reset, no sync since", func(f freedFixture) {
			f.synced(100 * day)
			f.checked(50 * day)
			f.reset()
		}, ""},
		{"a check before the reset, synced since", func(f freedFixture) {
			f.synced(100 * day)
			f.checked(50 * day)
			f.reset()
			f.holdsObject("disk")
			f.synced(31 * day)
		}, neverLine},
		{"a sync before the reset", func(f freedFixture) {
			f.synced(100 * day)
			f.reset()
			f.holdsObject("disk")
			f.synced(29 * day)
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreedFixture(t)
			f.holdsObject("disk")
			tc.make(f)
			v := f.report(f.cfg()).Volumes[0]
			if got := failureLines(v); got != tc.want {
				t.Errorf("lines = %q, want %q", got, tc.want)
			}
			target := v.Targets[0]
			if overdue := tc.want != ""; target.Unverified != overdue || (StateLabel(target) == "unverified") != overdue {
				t.Errorf("unverified = %v, state = %q, want overdue %v", target.Unverified, StateLabel(target), overdue)
			}
			if tc.want != "" && v.Level() != LevelWarn {
				t.Errorf("level = %v, want amber", v.Level())
			}
		})
	}
}

func (f freedFixture) reset() {
	f.t.Helper()
	if _, _, err := f.s.ResetDestination(context.Background(), "disk"); err != nil {
		f.t.Fatalf("ResetDestination: %v", err)
	}
}

// What stands against a destination has its own line, which is the only one.
func TestBuildOverdueLeavesAStandingFailureItsLine(t *testing.T) {
	f := newFreedFixture(t)
	f.holdsObject("disk")
	f.synced(100 * day)
	f.verifyPass(store.RunStatusFailed, "unchecked=1", 40*day)
	v := f.report(f.cfg()).Volumes[0]
	if len(v.VerifyFailures) != 1 || !strings.Contains(failureLines(v), "verify failed") {
		t.Fatalf("failures = %+v, want the failed pass alone", v.VerifyFailures)
	}
}

// An amber "disk holds offloaded files" needs a freed file that "disk" records.
func TestBuildOverdueNeedsAFreedFileThere(t *testing.T) {
	ctx := context.Background()
	mirrorCopy := func(f freedFixture, lost bool, displace bool) {
		rows, err := f.s.LoadVolumeIndex(ctx, f.volID)
		if err != nil {
			t.Fatalf("LoadVolumeIndex: %v", err)
		}
		folder, err := f.s.GetFolderByPath(ctx, f.volID, "")
		if err != nil {
			t.Fatalf("GetFolderByPath: %v", err)
		}
		id, err := f.s.BeginRemotePathCommit(ctx, store.RemotePathWrite{
			Destination: "disk", FolderID: folder.ID, Name: "a.txt",
			ContentID: rows["a.txt"].ContentID, RunID: f.indexed,
		})
		if err != nil {
			t.Fatalf("BeginRemotePathCommit: %v", err)
		}
		if err := f.s.ConfirmRemotePathsLive(ctx, id); err != nil {
			t.Fatalf("ConfirmRemotePathsLive: %v", err)
		}
		if displace {
			if err := f.s.BeginRemotePathsDisplace(ctx, f.indexed, id); err != nil {
				t.Fatalf("BeginRemotePathsDisplace: %v", err)
			}
			if err := f.s.ConfirmRemotePathsDisplaced(ctx, id); err != nil {
				t.Fatalf("ConfirmRemotePathsDisplaced: %v", err)
			}
		}
		if lost {
			if _, _, err := f.s.LoseStoredRemotePath(ctx, id, store.RemotePathLive, store.DestinationAlarm{
				Destination: "disk", Kind: store.AlarmKindVerifyMismatch, RaisedRunID: f.indexed,
			}); err != nil {
				t.Fatalf("LoseStoredRemotePath: %v", err)
			}
		}
	}
	cases := []struct {
		name  string
		holds func(f freedFixture)
		want  bool
	}{
		{"an object", func(f freedFixture) { f.holdsObject("disk") }, true},
		{"a pack member", func(f freedFixture) {
			if err := f.s.RecordPack(ctx, store.PackWrite{
				Pack:    store.Pack{PackKey: make([]byte, 32), CreatedRunID: f.indexed},
				Members: []store.PackMember{{ContentID: f.freed}},
			}, store.RemotePack{Destination: "disk", UploadedRunID: f.indexed}); err != nil {
				t.Fatalf("RecordPack: %v", err)
			}
		}, true},
		{"a live mirror copy", func(f freedFixture) { mirrorCopy(f, false, false) }, true},
		{"a displaced mirror copy", func(f freedFixture) { mirrorCopy(f, false, true) }, true},
		{"a lost mirror copy", func(f freedFixture) { mirrorCopy(f, true, false) }, false},
		{"nothing", func(freedFixture) {}, false},
		{"another destination's object", func(f freedFixture) { f.holdsObject("other") }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreedFixture(t)
			tc.holds(f)
			f.synced(31 * day)
			got := failureLines(f.report(f.cfg()).Volumes[0])
			if (got == neverLine) != tc.want || (!tc.want && got != "") {
				t.Errorf("lines = %q, want the line %v", got, tc.want)
			}
		})
	}
}

func TestBuildOverdueNeedsAFreedFileInTheFolder(t *testing.T) {
	s := setupStore(t)
	root, idx := indexTree(t, s, "docs")
	v, err := s.GetVolumeByName(context.Background(), "docs")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	f := freedFixture{t: t, s: s, root: root, volID: v.ID, indexed: idx.RunID}
	f.synced(31 * day)
	rows, err := s.LoadVolumeIndex(context.Background(), v.ID)
	if err != nil {
		t.Fatalf("LoadVolumeIndex: %v", err)
	}
	if err := s.InsertRemoteObject(context.Background(), store.RemoteObject{
		ContentID: rows["a.txt"].ContentID, Destination: "disk", UploadedRunID: idx.RunID,
	}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	if got := failureLines(f.report(f.cfg()).Volumes[0]); got != "" {
		t.Errorf("lines = %q, want none before any offload", got)
	}
	if _, _, err := s.BeginOffloadRunIfClear(context.Background(), v.ID); err != nil {
		t.Fatalf("BeginOffloadRunIfClear: %v", err)
	}
	if got := failureLines(f.report(f.cfg()).Volumes[0]); got != "" {
		t.Errorf("lines = %q, want none after an offload that freed nothing", got)
	}
}

// Each folder counts its own freed files and its own first sync.
func TestBuildOverdueOfTwoFoldersOnOneDestination(t *testing.T) {
	f := newFreedFixture(t)
	f.holdsObject("disk")
	f.synced(31 * day)
	recentRoot, _ := indexTree(t, f.s, "recent")
	recent, err := f.s.GetVolumeByName(context.Background(), "recent")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	f.free(recent.ID, "b.txt")
	f.syncRun(recent.ID, "disk", store.RunStatusSuccess, day)

	cfg := f.cfg()
	cfg.Volumes["recent"] = &config.Volume{Name: "recent", Path: recentRoot, SyncTo: []string{"disk"}, OffloadRequires: []string{"disk"}}
	rep := f.report(cfg)
	if got := failureLines(rep.Volumes[0]); got != neverLine {
		t.Errorf("docs lines = %q, want %q", got, neverLine)
	}
	if got := failureLines(rep.Volumes[1]); got != "" {
		t.Errorf("recent lines = %q, want none", got)
	}
}

func TestBuildOverdueLimit(t *testing.T) {
	cases := []struct {
		name               string
		own, agent         time.Duration
		synced             time.Duration
		wantAmber, noAgent bool
	}{
		{name: "the destination's own limit", own: 2 * day, synced: 3 * day, wantAmber: true, noAgent: true},
		{name: "the [agent] limit", agent: 2 * day, synced: 3 * day, wantAmber: true},
		{name: "the destination's limit wins", own: 60 * day, agent: 2 * day, synced: 31 * day},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreedFixture(t)
			f.holdsObject("disk")
			f.synced(tc.synced)
			cfg := f.cfg()
			cfg.Destinations["disk"].VerifyWarnAfter = tc.own
			if !tc.noAgent {
				cfg.Agent = &config.Agent{VerifyWarnAfter: tc.agent}
			}
			if got := failureLines(f.report(cfg).Volumes[0]) != ""; got != tc.wantAmber {
				t.Errorf("amber = %v, want %v", got, tc.wantAmber)
			}
		})
	}
}

// Only a destination `verify` runs on here turns amber.
func TestBuildOverdueNeedsAVerifiableDestination(t *testing.T) {
	cases := map[string]func(cfg *config.Config){
		"kopia":   func(cfg *config.Config) { cfg.Destinations["disk"] = &config.Destination{Name: "disk", Type: "kopia"} },
		"relayed": func(cfg *config.Config) { delete(cfg.Destinations, "disk") },
		"a machine": func(cfg *config.Config) {
			delete(cfg.Destinations, "disk")
			cfg.Nodes["disk"] = &config.Node{Name: "disk"}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFreedFixture(t)
			f.holdsObject("disk")
			f.synced(31 * day)
			cfg := f.cfg()
			change(cfg)
			if got := failureLines(f.report(cfg).Volumes[0]); got != "" {
				t.Errorf("lines = %q, want none", got)
			}
		})
	}
}

// A destination no folder names any more still holds the freed files.
func TestBuildOverdueWithoutATargetRow(t *testing.T) {
	f := newFreedFixture(t)
	f.holdsObject("disk")
	f.synced(31 * day)
	self, err := f.s.GetSelfNode(context.Background())
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	if err := f.s.UpsertDestinationRunIDVerified(context.Background(), f.volID, "disk", self.ID, f.indexed, store.VerifyMethodFingerprint, false); err != nil {
		t.Fatalf("seed vector: %v", err)
	}
	cfg := f.cfg()
	cfg.Volumes["docs"].SyncTo, cfg.Volumes["docs"].OffloadRequires = nil, nil
	v := f.report(cfg).Volumes[0]
	if got := failureLines(v); got != neverLine || v.Level() != LevelWarn {
		t.Errorf("lines = %q level = %v, want the line and amber", got, v.Level())
	}
}

func TestFleetLastVerifiedIsTheLastCheck(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		change func(f freedFixture, cfg *config.Config)
		want   string
	}{
		{"checked", func(f freedFixture, _ *config.Config) { f.checked(5 * day) }, "5d ago"},
		{"never checked", func(freedFixture, *config.Config) {}, "never"},
		{"an incomplete check", func(f freedFixture, _ *config.Config) {
			f.verifyPass(store.RunStatusSuccess, "unchecked=1", day)
		}, "never"},
		{"a check before the reset", func(f freedFixture, _ *config.Config) {
			f.checked(5 * day)
			f.reset()
		}, "never"},
		{"relayed", func(_ freedFixture, cfg *config.Config) { delete(cfg.Destinations, "disk") }, "unknown"},
		{"a machine", func(_ freedFixture, cfg *config.Config) {
			delete(cfg.Destinations, "disk")
			cfg.Nodes["disk"] = &config.Node{Name: "disk"}
		}, "unknown"},
		{"kopia", func(_ freedFixture, cfg *config.Config) {
			cfg.Destinations["disk"] = &config.Destination{Name: "disk", Type: "kopia"}
		}, "0s ago"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFreedFixture(t)
			self, err := f.s.GetSelfNode(ctx)
			if err != nil {
				t.Fatalf("GetSelfNode: %v", err)
			}
			cfg := f.cfg()
			tc.change(f, cfg)
			method := store.VerifyMethodFingerprint
			switch {
			case cfg.Nodes["disk"] != nil:
				method = store.VerifyMethodPeer
			case cfg.Destinations["disk"] != nil && cfg.Destinations["disk"].Type == "kopia":
				method = store.VerifyMethodKopia
			}
			if err := f.s.UpsertDestinationRunIDVerified(ctx, f.volID, "disk", self.ID, f.indexed, method, false); err != nil {
				t.Fatalf("seed vector: %v", err)
			}
			p := fleetPlace(t, f.report(cfg), "disk")
			if got := FleetVerifiedLabel(p); got != tc.want {
				t.Errorf("LAST VERIFIED = %q, want %q", got, tc.want)
			}
		})
	}
}
