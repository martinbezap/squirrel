package status

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// presence is a volume "photos" of three files whose targets are a mirror, a
// packed destination and the machine nas.
type presence struct {
	t    *testing.T
	s    *store.Store
	root string
	vol  store.Volume
	cfg  *config.Config
}

func newPresence(t *testing.T, syncTo ...string) presence {
	t.Helper()
	s := setupStore(t)
	root, _ := indexTree(t, s, "photos")
	vol, err := s.GetVolumeByName(context.Background(), "photos")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	cfg := cfgFor("photos", root, syncTo, nil, []string{"mirror", "packed"}, []string{"nas", "laptop"})
	cfg.Destinations["mirror"] = &config.Destination{Name: "mirror", Type: "local", Format: config.FormatMirror}
	// The synthetic records name no key, which counts on a mirror only.
	cfg.Destinations["packed"] = &config.Destination{Name: "packed", Type: "local", Format: config.FormatMirror}
	return presence{t: t, s: s, root: root, vol: vol, cfg: cfg}
}

func (p presence) node(name string) sql.NullInt64 {
	p.t.Helper()
	node, err := p.s.GetOrCreateOriginNode(context.Background(), name)
	if err != nil {
		p.t.Fatalf("GetOrCreateOriginNode: %v", err)
	}
	return sql.NullInt64{Int64: node.ID, Valid: true}
}

// startPush begins a push to target and returns what ends it: the run succeeds
// and the target's vector advances to what was present when it started.
func (p presence) startPush(target string) (finish func()) {
	p.t.Helper()
	ctx := context.Background()
	spec := store.SyncRunSpec{VolumeID: p.vol.ID, Destination: target}
	method := store.VerifyMethodPresenceSize
	if p.cfg.Nodes[target] != nil {
		spec.PeerNodeID, method = p.node(target), store.VerifyMethodPeer
	}
	id, blocker, err := p.s.BeginSyncRunIfClear(ctx, spec)
	if err != nil || blocker != nil {
		p.t.Fatalf("begin push to %s: err=%v blocker=%+v", target, err, blocker)
	}
	self, err := p.s.GetSelfNode(ctx)
	if err != nil {
		p.t.Fatalf("GetSelfNode: %v", err)
	}
	sent, err := p.s.PresentOriginMaxima(ctx, p.vol.ID, self.ID)
	if err != nil {
		p.t.Fatalf("PresentOriginMaxima: %v", err)
	}
	return func() {
		p.t.Helper()
		if err := p.s.FinishRun(ctx, id, store.RunStatusSuccess, "", 3); err != nil {
			p.t.Fatalf("finish push to %s: %v", target, err)
		}
		if err := p.s.AdvanceDestinationVectorTo(ctx, p.vol.ID, target, method, sent); err != nil {
			p.t.Fatalf("advance vector of %s: %v", target, err)
		}
	}
}

func (p presence) push(targets ...string) {
	p.t.Helper()
	for _, target := range targets {
		p.startPush(target)()
	}
}

// startInbound begins a push from the machine sender and returns what delivers
// one file, first seen on origin at originRun, and what ends it.
func (p presence) startInbound(sender string) (deliver func(name, origin string, originRun int64), finish func()) {
	p.t.Helper()
	ctx := context.Background()
	run, err := p.s.BeginPeerSyncRun(ctx, p.vol.ID, p.node(sender).Int64, 1, sender)
	if err != nil {
		p.t.Fatalf("BeginPeerSyncRun: %v", err)
	}
	deliver = func(name, origin string, originRun int64) {
		p.t.Helper()
		sum := blake3.Sum256([]byte(name))
		row := store.FileRow{VolumeID: p.vol.ID, Path: name, Blake3: sum[:], SizeBytes: int64(len(name)), MtimeNs: 1,
			Status: store.StatusPresent, FirstSeenRunID: run, LastSeenRunID: run, IndexedAtNs: 1}
		if err := p.s.Upsert(ctx, row, &store.Provenance{NodeID: p.node(origin).Int64, RunID: originRun}); err != nil {
			p.t.Fatalf("Upsert: %v", err)
		}
	}
	return deliver, func() {
		p.t.Helper()
		if err := p.s.FinishRun(ctx, run, store.RunStatusSuccess, "", 1); err != nil {
			p.t.Fatalf("finish inbound push: %v", err)
		}
	}
}

func (p presence) receive(sender, name, origin string, originRun int64) {
	p.t.Helper()
	deliver, finish := p.startInbound(sender)
	deliver(name, origin, originRun)
	finish()
}

func (p presence) index() {
	p.t.Helper()
	if _, err := index.Index(context.Background(), p.s, p.root, index.Options{Name: "photos"}); err != nil {
		p.t.Fatalf("index: %v", err)
	}
}

// wantPlaces checks the fleet row and DURABLE of each target.
func (p presence) wantPlaces(state FleetState, missing int, durable Durable, targets ...string) {
	p.t.Helper()
	rep, err := Build(context.Background(), p.s, p.cfg)
	if err != nil {
		p.t.Fatalf("Build: %v", err)
	}
	for _, name := range targets {
		place := fleetPlace(p.t, rep, name)
		if place.State != state || place.Missing != missing {
			p.t.Errorf("%s: %s, %d missing; want %s, %d", name, place.State, place.Missing, state, missing)
		}
		for _, target := range rep.Volumes[0].Targets {
			if target.Name == name && DurableLabel(target) != string(durable) {
				p.t.Errorf("%s: DURABLE %s, want %s", name, DurableLabel(target), durable)
			}
		}
	}
}

func TestMissingCountsAFileThatCameBackAfterThePush(t *testing.T) {
	all := []string{"mirror", "packed", "nas"}
	p := newPresence(t, all...)
	file := filepath.Join(p.root, "a.txt")
	content, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	p.index()
	p.push(all...)
	p.wantPlaces(FleetSame, 0, DurableYes, all...)

	if err := os.WriteFile(file, content, 0o644); err != nil {
		t.Fatal(err)
	}
	p.index()
	p.wantPlaces(FleetBehind, 1, DurableNo, all...)

	p.push(all...)
	p.wantPlaces(FleetSame, 0, DurableYes, all...)
}

func TestMissingCountsAFileThatArrivedDuringAPush(t *testing.T) {
	for name, startedBefore := range map[string]bool{"its run started before the push": true, "its run started during the push": false} {
		t.Run(name, func(t *testing.T) {
			p := newPresence(t, "mirror")
			p.receive("laptop", "newer.jpg", "laptop", 10)
			var deliver func(string, string, int64)
			var finishInbound func()
			if startedBefore {
				deliver, finishInbound = p.startInbound("laptop")
			}
			finishPush := p.startPush("mirror")
			if !startedBefore {
				deliver, finishInbound = p.startInbound("laptop")
			}
			deliver("older.jpg", "laptop", 9)
			finishInbound()
			finishPush()
			p.wantPlaces(FleetBehind, 1, DurableNo, "mirror")

			p.push("mirror")
			p.wantPlaces(FleetSame, 0, DurableYes, "mirror")
		})
	}
}

// A machine holds what it sent here, whatever this machine's pushes to it cover.
func TestMissingLeavesOutWhatTheMachineSentHere(t *testing.T) {
	p := newPresence(t, "nas", "laptop")
	p.push("nas", "laptop")
	p.receive("laptop", "new.jpg", "laptop", 5)
	p.wantPlaces(FleetSame, 0, DurableYes, "laptop")
	p.wantPlaces(FleetBehind, 1, DurableNo, "nas")
}

func (p presence) row(name string) store.FileRow {
	p.t.Helper()
	row, err := p.s.GetByPath(context.Background(), p.vol.ID, name)
	if err != nil {
		p.t.Fatalf("GetByPath: %v", err)
	}
	return row
}

// free records the files as offloaded and deletes them.
func (p presence) free(names ...string) {
	p.t.Helper()
	ctx := context.Background()
	run, _, err := p.s.BeginOffloadRunIfClear(ctx, p.vol.ID)
	if err != nil {
		p.t.Fatalf("BeginOffloadRunIfClear: %v", err)
	}
	for _, name := range names {
		if err := p.s.MarkOffloaded(ctx, p.vol.ID, name, p.row(name).ContentID, run); err != nil {
			p.t.Fatalf("MarkOffloaded: %v", err)
		}
		if err := os.Remove(filepath.Join(p.root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			p.t.Fatal(err)
		}
	}
	if err := p.s.FinishRun(ctx, run, store.RunStatusSuccess, "", int64(len(names))); err != nil {
		p.t.Fatalf("finish offload: %v", err)
	}
}

// record gives destination an upload record of each file.
func (p presence) record(destination string, names ...string) {
	p.t.Helper()
	for _, name := range names {
		row := p.row(name)
		object := store.RemoteObject{ContentID: row.ContentID, Destination: destination, UploadedRunID: row.FirstSeenRunID}
		if err := p.s.InsertRemoteObject(context.Background(), object); err != nil {
			p.t.Fatalf("InsertRemoteObject: %v", err)
		}
	}
}

// wantRow checks what the fleet table prints for a place, and that freed files
// it lacks give it no warning colour.
func (p presence) wantRow(name, state, missing string, level Level) {
	p.t.Helper()
	rep, err := Build(context.Background(), p.s, p.cfg)
	if err != nil {
		p.t.Fatalf("Build: %v", err)
	}
	place := fleetPlace(p.t, rep, name)
	if FleetStateLabel(place) != state || FleetMissingLabel(place) != missing || place.Level != level {
		p.t.Errorf("%s: %s, %s missing, %v; want %s, %s, %v", name,
			FleetStateLabel(place), FleetMissingLabel(place), place.Level, state, missing, level)
	}
}

func TestMissingCountsFreedFilesADestinationHasNoRecordOf(t *testing.T) {
	p := newPresence(t, "mirror", "packed")
	p.push("mirror", "packed")
	p.record("mirror", "a.txt", "b.txt", "c.txt")
	p.record("packed", "b.txt")
	p.free("a.txt", "b.txt")
	p.wantRow("mirror", "same", "0", LevelOK)
	p.wantRow("packed", "behind", "1", LevelOK)
}

func TestMissingCountsALostCopyOfAFreedFile(t *testing.T) {
	p := newPresence(t, "packed")
	p.push("packed")
	p.record("packed", "a.txt", "b.txt", "c.txt")
	p.free("a.txt")
	alarm := store.DestinationAlarm{Destination: "packed", Kind: store.AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: p.row("a.txt").FirstSeenRunID}
	if _, err := p.s.LoseUpload(context.Background(), store.ObjectUpload, p.row("a.txt").ContentID, alarm, false); err != nil {
		t.Fatalf("LoseUpload: %v", err)
	}
	p.wantRow("packed", "behind", "1", LevelOK)
}

// A destination added after the files were freed can never get them.
func TestMissingCountsFreedFilesANewDestinationCanNotGet(t *testing.T) {
	p := newPresence(t, "mirror")
	p.push("mirror")
	p.record("mirror", "a.txt", "b.txt", "c.txt")
	p.free("a.txt", "b.txt")

	p.cfg.Volumes["photos"].SyncTo = []string{"mirror", "packed"}
	p.wantRow("packed", "behind", "3", LevelWarn)

	p.push("packed")
	p.record("packed", "c.txt")
	p.wantRow("packed", "behind", "2", LevelOK)
}

func TestMissingCountsFreedFilesAfterAReset(t *testing.T) {
	p := newPresence(t, "mirror")
	p.push("mirror")
	p.record("mirror", "a.txt", "b.txt", "c.txt")
	p.free("a.txt", "b.txt")
	if _, _, err := p.s.ResetDestination(context.Background(), "mirror"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	p.wantRow("mirror", "behind", "3", LevelWarn)

	p.push("mirror")
	p.record("mirror", "c.txt")
	p.wantRow("mirror", "behind", "2", LevelOK)
}

// A machine and a kopia repository keep no record per file, so their recorded
// coverage and the last push answer.
func TestMissingCountsFreedFilesAPlaceWithoutRecordsNeverGot(t *testing.T) {
	p := newPresence(t, "nas", "mirror")
	p.cfg.Destinations["mirror"] = &config.Destination{Name: "mirror", Type: "kopia"}
	p.push("nas", "mirror")
	p.free("a.txt", "b.txt")
	p.wantRow("nas", "same", "0", LevelOK)
	p.wantRow("mirror", "same", "0", LevelOK)

	p.cfg.Volumes["photos"].SyncTo = []string{"nas", "mirror", "laptop"}
	p.wantRow("laptop", "behind", "3", LevelWarn)

	p.push("laptop")
	p.wantRow("laptop", "behind", "2", LevelOK)
}

// add writes new files into the folder and indexes them.
func (p presence) add(names ...string) {
	p.t.Helper()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(p.root, name), []byte(name), 0o644); err != nil {
			p.t.Fatal(err)
		}
	}
	p.index()
}

func TestMissingCountsFreedFilesThatWereGoneBeforeTheNextPush(t *testing.T) {
	p := newPresence(t, "nas", "mirror")
	p.cfg.Destinations["mirror"] = &config.Destination{Name: "mirror", Type: "kopia"}
	p.push("nas", "mirror")
	p.add("d.txt", "e.txt")
	p.free("d.txt", "e.txt")
	p.add("f.txt")
	p.push("nas", "mirror")
	p.wantRow("nas", "behind", "2", LevelOK)
	p.wantRow("mirror", "behind", "2", LevelOK)
	p.wantUnheld(2, "d.txt")
}

func TestMissingCountsFreedFilesThatArrivedDuringThePush(t *testing.T) {
	p := newPresence(t, "nas")
	deliver, finishInbound := p.startInbound("phone")
	deliver("new.jpg", "phone", 5)
	finishPush := p.startPush("nas")
	finishInbound()
	finishPush()
	p.free("new.jpg")
	p.wantRow("nas", "behind", "1", LevelOK)
}

func TestMissingCountsFreedFilesAPlaceWithoutRecordsLostInAReset(t *testing.T) {
	p := newPresence(t, "mirror")
	p.cfg.Destinations["mirror"] = &config.Destination{Name: "mirror", Type: "kopia"}
	p.push("mirror")
	p.free("a.txt", "b.txt")
	if _, _, err := p.s.ResetDestination(context.Background(), "mirror"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	p.push("mirror")
	p.wantRow("mirror", "behind", "2", LevelOK)
}

// A freed file the machine sent here counts as held there, like a present one.
func TestMissingLeavesOutFreedFilesTheMachineSentHere(t *testing.T) {
	p := newPresence(t, "laptop")
	p.push("laptop")
	p.receive("laptop", "new.jpg", "laptop", 5)
	p.free("new.jpg")
	p.wantRow("laptop", "same", "0", LevelOK)
}
