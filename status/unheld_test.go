package status

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// verify gives destination a verified record of each file.
func (p presence) verify(destination string, names ...string) {
	p.t.Helper()
	for _, name := range names {
		row := p.row(name)
		object := store.RemoteObject{
			ContentID: row.ContentID, Destination: destination, UploadedRunID: row.FirstSeenRunID,
			ChecksumAlgo: sql.NullString{String: "blake3", Valid: true}, Checksum: sql.NullString{String: "sum", Valid: true},
			VerifiedAtNs: sql.NullInt64{Int64: store.NowNs(), Valid: true},
		}
		if err := p.s.InsertRemoteObject(context.Background(), object); err != nil {
			p.t.Fatalf("InsertRemoteObject: %v", err)
		}
	}
}

// wantUnheld checks the line for freed files nothing is proven to hold, and that
// the volume is amber while it stands.
func (p presence) wantUnheld(count int, first string) {
	p.t.Helper()
	rep, err := Build(context.Background(), p.s, p.cfg)
	if err != nil {
		p.t.Fatalf("Build: %v", err)
	}
	vs := rep.Volumes[0]
	line := UnheldLabel(vs)
	if count == 0 {
		if vs.Unheld != 0 || line != "" {
			p.t.Errorf("unheld = %d, line %q; want none", vs.Unheld, line)
		}
		return
	}
	if vs.Unheld != count || !strings.Contains(line, first) || !strings.Contains(line, "no proven copy") {
		p.t.Errorf("unheld = %d, line %q; want %d, naming %s", vs.Unheld, line, count, first)
	}
	if vs.Level() < LevelWarn {
		p.t.Errorf("volume level = %v, want at least amber", vs.Level())
	}
}

// freedOnPacked is a volume whose files a.txt and b.txt were freed, with a
// verified record of all three on the packed destination.
func freedOnPacked(t *testing.T) presence {
	t.Helper()
	p := newPresence(t, "packed")
	p.push("packed")
	p.verify("packed", "a.txt", "b.txt", "c.txt")
	p.free("a.txt", "b.txt")
	return p
}

func TestUnheldNamesFreedFilesOfADestinationThatLeftTheConfig(t *testing.T) {
	p := freedOnPacked(t)
	p.wantUnheld(0, "")

	p.cfg.Volumes["photos"].SyncTo = nil
	delete(p.cfg.Destinations, "packed")
	p.wantUnheld(2, "a.txt")
}

func TestUnheldAfterAResetAndAfterALoss(t *testing.T) {
	p := freedOnPacked(t)
	alarm := store.DestinationAlarm{Destination: "packed", Kind: store.AlarmKindVerifyMismatch, Detail: "gone", RaisedRunID: p.row("c.txt").FirstSeenRunID}
	if _, err := p.s.LoseUpload(context.Background(), store.ObjectUpload, p.row("a.txt").ContentID, alarm, false); err != nil {
		t.Fatalf("LoseUpload: %v", err)
	}
	p.wantUnheld(1, "a.txt")

	if _, _, err := p.s.ResetDestination(context.Background(), "packed"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	p.wantUnheld(2, "a.txt")
}

// A record that no check confirmed, and a kopia repository, prove nothing.
func TestUnheldNeedsAVerifiedRecord(t *testing.T) {
	p := newPresence(t, "packed", "mirror")
	p.cfg.Destinations["mirror"] = &config.Destination{Name: "mirror", Type: "kopia", Layout: config.LayoutMirror}
	p.push("packed", "mirror")
	p.record("packed", "a.txt")
	p.free("a.txt")
	p.wantUnheld(1, "a.txt")
}

func TestUnheldWithoutTheKey(t *testing.T) {
	p := newPresence(t, "packed")
	p.cfg.Destinations["packed"].Encrypted = true
	p.push("packed")
	row := p.row("a.txt")
	if err := p.s.InsertRemoteObject(context.Background(), store.RemoteObject{
		ContentID: row.ContentID, Destination: "packed", UploadedRunID: row.FirstSeenRunID, KeyFingerprints: []string{"gone"},
		ChecksumAlgo: sql.NullString{String: "blake3", Valid: true}, Checksum: sql.NullString{String: "sum", Valid: true},
		VerifiedAtNs: sql.NullInt64{Int64: store.NowNs(), Valid: true},
	}); err != nil {
		t.Fatalf("InsertRemoteObject: %v", err)
	}
	p.free("a.txt")
	p.wantUnheld(1, "a.txt")
}

// A machine holds a freed file by the coverage this machine recorded there.
func TestUnheldLeavesOutFilesFreedOnAMachinesWord(t *testing.T) {
	p := newPresence(t, "nas")
	p.push("nas")
	p.free("a.txt", "b.txt")
	p.wantUnheld(0, "")

	p.push("nas")
	p.cfg.Volumes["photos"].SyncTo = nil
	p.wantUnheld(0, "")
	delete(p.cfg.Nodes, "nas")
	p.wantUnheld(2, "a.txt")
}

// A file the last push to the machine ran before it first appeared isn't there,
// whatever its coverage reaches.
func TestUnheldAMachineThatWasNotPushedToSinceTheFileAppeared(t *testing.T) {
	p := newPresence(t, "nas")
	p.receive("phone", "newer.jpg", "phone", 10)
	p.push("nas")
	p.receive("phone", "older.jpg", "phone", 9)
	p.free("older.jpg")
	p.wantUnheld(1, "older.jpg")
}

func TestUnheldLeavesOutContentThatIsStillInAFolder(t *testing.T) {
	p := newPresence(t, "packed")
	content, err := os.ReadFile(filepath.Join(p.root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.root, "copy-of-a.txt"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	p.index()
	p.free("a.txt")
	p.wantUnheld(0, "")
}

// The line names the command that says where a copy may still be, and the line
// for tombstoned files the command that lists them.
func TestUnheldAndAcceptedLabels(t *testing.T) {
	for count, want := range map[int][2]string{
		1: {"1 offloaded file has no proven copy (a.jpg): `squirrel tombstone photos` says where a copy may still be and how to accept the loss. It changes nothing.",
			"1 offloaded file is gone forever, which you accepted: `squirrel tombstone photos` lists it"},
		3: {"3 offloaded files have no proven copy (first a.jpg): `squirrel tombstone photos` says where a copy may still be and how to accept the loss. It changes nothing.",
			"3 offloaded files are gone forever, which you accepted: `squirrel tombstone photos` lists them"},
	} {
		v := VolumeStatus{Name: "photos", Indexed: true, Unheld: count, UnheldFirst: "a.jpg", Accepted: count}
		if got := UnheldLabel(v); got != want[0] {
			t.Errorf("UnheldLabel of %d = %q, want %q", count, got, want[0])
		}
		if got := AcceptedLabel(v); got != want[1] {
			t.Errorf("AcceptedLabel of %d = %q, want %q", count, got, want[1])
		}
	}
	if v := (VolumeStatus{Indexed: true, Accepted: 2}); v.Level() >= LevelWarn {
		t.Errorf("level with only tombstoned files = %v, want below amber", v.Level())
	}
	if got := UnheldLabel(VolumeStatus{Unheld: 1, UnheldFirst: "a\x1bb"}); strings.ContainsRune(got, '\x1b') {
		t.Errorf("line carries an escape: %q", got)
	}
}
