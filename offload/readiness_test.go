package offload

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// mixedRecords is a volume whose files are recorded in every way check tells
// apart, on a clear packed destination, a mirror, an encrypted destination and
// a peer node.
type mixedRecords struct {
	t      *testing.T
	s      *store.Store
	volume store.Volume
	root   string
	push   int64
}

// content is the row of the file at name.
func (m *mixedRecords) content(name string) int64 {
	return rowAt(m.t, m.s, m.volume.ID, name).ContentID
}

// object records name's content as an object on destination, verified unless
// withdrawn, sealed under keys.
func (m *mixedRecords) object(name, destination string, verified bool, keys ...string) {
	m.t.Helper()
	o := store.RemoteObject{ContentID: m.content(name), Destination: destination, UploadedRunID: m.push, KeyFingerprints: keys}
	o.ChecksumAlgo, o.Checksum, o.VerifiedAtNs = landedChecksum(true)
	if !verified {
		o.VerifiedAtNs = sql.NullInt64{}
	}
	if err := m.s.InsertRemoteObject(context.Background(), o); err != nil {
		m.t.Fatalf("InsertRemoteObject(%s on %s): %v", name, destination, err)
	}
}

// pack records name's content as the one member of a pack on destination.
func (m *mixedRecords) pack(name, destination string, keys ...string) {
	m.t.Helper()
	key := blake3.Sum256([]byte(name + destination))
	upload := store.RemotePack{Destination: destination, UploadedRunID: m.push, KeyFingerprints: keys}
	upload.ChecksumAlgo, upload.Checksum, upload.VerifiedAtNs = landedChecksum(true)
	if err := m.s.RecordPack(context.Background(), store.PackWrite{
		Pack:    store.Pack{PackKey: key[:], SizeBytes: 1, CreatedRunID: m.push},
		Members: []store.PackMember{{ContentID: m.content(name), ByteOffset: 512, ByteLength: 1}},
	}, upload); err != nil {
		m.t.Fatalf("RecordPack(%s on %s): %v", name, destination, err)
	}
}

// copyOnMirror records a verified live copy of name on the mirror.
func (m *mixedRecords) copyOnMirror(name string) {
	m.t.Helper()
	ctx := context.Background()
	folder, err := m.s.GetOrCreateFolder(ctx, m.volume.ID, "")
	if err != nil {
		m.t.Fatal(err)
	}
	id, err := m.s.BeginRemotePathCommit(ctx, store.RemotePathWrite{
		Destination: "mirror", FolderID: folder, Name: name, ContentID: m.content(name),
		RunID: m.push, ChecksumAlgo: store.ChecksumAlgoBlake3, Checksum: "deadbeef", VerifiedAtNs: store.NowNs(),
	})
	if err != nil {
		m.t.Fatalf("BeginRemotePathCommit(%s): %v", name, err)
	}
	if err := m.s.ConfirmRemotePathsLive(ctx, id); err != nil {
		m.t.Fatal(err)
	}
}

// fromAnotherMachine adds a present file whose content node introduced in run.
func (m *mixedRecords) fromAnotherMachine(name string, node, run int64) {
	m.t.Helper()
	writeFile(m.t, filepath.Join(m.root, name), name)
	digest := blake3.Sum256([]byte(name))
	receive, err := m.s.BeginIndexRun(context.Background(), store.RunKindIndex, m.volume.ID, false)
	if err != nil {
		m.t.Fatal(err)
	}
	if err := m.s.Upsert(context.Background(), store.FileRow{
		VolumeID: m.volume.ID, Path: name, Blake3: digest[:], SizeBytes: int64(len(name)), MtimeNs: 1,
		Status: store.StatusPresent, FirstSeenRunID: receive, LastSeenRunID: receive, IndexedAtNs: store.NowNs(),
	}, &store.Provenance{NodeID: node, RunID: run}); err != nil {
		m.t.Fatalf("Upsert(%s): %v", name, err)
	}
	if err := m.s.FinishRun(context.Background(), receive, store.RunStatusSuccess, "", 1); err != nil {
		m.t.Fatal(err)
	}
}

func setupMixedRecords(t *testing.T) *mixedRecords {
	t.Helper()
	root := t.TempDir()
	names := []string{"object", "member", "mirrored", "sealed", "lost-key", "unchecked-key", "two-keys", "withdrawn", "twin-a", "twin-b", "bare"}
	for _, name := range names {
		content := name
		if name == "twin-b" {
			content = "twin-a"
		}
		writeFile(t, filepath.Join(root, name), content)
	}
	s := setupStore(t)
	indexed := indexVolume(t, s, root)
	m := &mixedRecords{t: t, s: s, volume: testVolume(t, s), root: root}
	other, err := s.GetOrCreateOriginNode(context.Background(), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	m.fromAnotherMachine("covered-elsewhere", other.ID, 3)
	m.fromAnotherMachine("behind-elsewhere", other.ID, 9)
	for _, target := range []string{"packed", "mirror", "sealed", "nas"} {
		method := store.VerifyMethodPresenceSize
		if target == "nas" {
			method = store.VerifyMethodPeer
		}
		for node, run := range map[int64]int64{selfNode(t, s).ID: indexed.RunID, other.ID: 5} {
			if err := s.UpsertDestinationRunIDVerified(context.Background(), m.volume.ID, target, node, run, method, false); err != nil {
				t.Fatal(err)
			}
		}
		if target == "nas" {
			recordPush(t, s, m.volume.ID, target)
			continue
		}
		m.push = recordDestinationPush(t, s, m.volume.ID, target)
	}
	return m
}

// TestBulkReadsRefuseWhatPerFileReadsRefuse: Readiness reads proofs and
// introduction runs at once, offload one by one, and both judge each file the
// same on each target.
func TestBulkReadsRefuseWhatPerFileReadsRefuse(t *testing.T) {
	ctx := context.Background()
	m := setupMixedRecords(t)
	m.object("object", "packed", true)
	m.object("object", "sealed", true, "held")
	m.copyOnMirror("object")
	m.pack("member", "packed")
	m.pack("member", "sealed", "held")
	m.copyOnMirror("mirrored")
	m.object("sealed", "sealed", true, "held")
	m.object("lost-key", "sealed", true, "lost")
	m.object("unchecked-key", "sealed", true, "unchecked")
	m.object("two-keys", "sealed", true, "lost")
	m.pack("two-keys", "sealed", "unchecked")
	m.object("withdrawn", "packed", false)
	m.object("twin-a", "packed", true)
	m.object("covered-elsewhere", "packed", true)
	m.object("behind-elsewhere", "packed", true)

	require := []string{"packed", "mirror", "sealed", "nas"}
	dests := destinationsNamed("packed", "mirror", "sealed")
	dests["sealed"].Encrypted = true
	refusal := func(needed []string) (string, string) {
		if slices.Equal(needed, []string{"held"}) {
			return "", ""
		}
		return "needs " + needed[0], "bring " + needed[0] + " back"
	}
	refusals := func(bulk bool) map[string][]Failure {
		g, err := loadGate(ctx, m.s, m.volume.ID, require, dests, refusal, store.NowNs(), 0)
		if err != nil {
			t.Fatal(err)
		}
		idx, err := LoadIndex(ctx, m.s, m.volume.ID)
		if err != nil {
			t.Fatal(err)
		}
		if bulk {
			if err := g.readInBulk(ctx, idx); err != nil {
				t.Fatal(err)
			}
		}
		out := map[string][]Failure{}
		for path, row := range idx.Rows {
			if out[path], err = g.check(ctx, row); err != nil {
				t.Fatalf("check %s: %v", path, err)
			}
		}
		return out
	}

	perFile, bulk := refusals(false), refusals(true)
	for path, want := range perFile {
		if !reflect.DeepEqual(bulk[path], want) {
			t.Errorf("%s: bulk refusals = %v, per file %v", path, bulk[path], want)
		}
	}

	rep, err := Readiness(ctx, m.s, ReadinessOptions{VolumeID: m.volume.ID, Require: require, RequireDests: dests, Nodes: map[string]*config.Node{"nas": {}}, KeyRefusal: refusal})
	if err != nil {
		t.Fatal(err)
	}
	counted := map[string]int{}
	for _, failures := range perFile {
		for _, f := range failures {
			counted[f.Target]++
		}
	}
	if !reflect.DeepEqual(rep.RefusedFiles, counted) || rep.PresentFiles != len(perFile) {
		t.Errorf("Readiness refuses %v of %d, per file %v of %d", rep.RefusedFiles, rep.PresentFiles, counted, len(perFile))
	}
	want := map[string]int{"packed": 8, "mirror": 11, "sealed": 10, "nas": 1}
	if !reflect.DeepEqual(counted, want) {
		t.Errorf("refused per target = %v, want %v", counted, want)
	}
}
