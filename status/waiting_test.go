package status

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// emptied is a volume of 25 files whose folder on the disk is empty now, all of them
// agreed with each of the machines.
func emptied(t *testing.T, machines ...string) presence {
	t.Helper()
	p := newPresence(t, machines...)
	ctx := context.Background()
	for i := range 22 {
		if err := os.WriteFile(filepath.Join(p.root, fmt.Sprintf("more %d.txt", i)), []byte{byte(i)}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scan := func() {
		if _, err := index.Index(ctx, p.s, p.root, index.Options{Name: "photos"}); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	rows, err := p.s.LoadVolumeIndex(ctx, p.vol.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range machines {
		peer := store.Peer{NodeID: p.node(name).Int64, VolumeID: p.vol.ID}
		if err := p.s.SetPeerMode(ctx, peer, pathselect.Mode{Name: pathselect.ModeMutable}); err != nil {
			t.Fatal(err)
		}
		for rel, row := range rows {
			if err := p.s.Agree(ctx, peer, []store.AgreedFile{{Path: rel, Blake3: row.Blake3}}); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(filepath.Join(p.root, rel))
		}
	}
	scan()
	return p
}

func TestDeletionsThatWaitAreAmber(t *testing.T) {
	p := emptied(t, "nas", "laptop")

	rep, err := Build(t.Context(), p.s, p.cfg)
	if err != nil {
		t.Fatal(err)
	}

	lines := WaitingLabels(rep.Volumes[0])
	if len(lines) != 1 || !strings.Contains(lines[0], "25 file(s)") || !strings.Contains(lines[0], "squirrel sync photos --confirm-deletions") {
		t.Errorf("lines = %q, want one about 25 files", lines)
	}
	if level := rep.Volumes[0].Level(); level < LevelWarn {
		t.Errorf("level = %v, want at least amber", level)
	}
}

// TestNoDeletionWaitsForAMachineWhichHasNotAnsweredTheMode: the laptop's own
// config says nothing about what the other machine will delete.
func TestNoDeletionWaitsForAMachineWhichHasNotAnsweredTheMode(t *testing.T) {
	p := emptied(t, "nas")
	db, err := sql.Open("sqlite", p.s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`DELETE FROM peer_modes`); err != nil {
		t.Fatal(err)
	}
	p.cfg.Volumes["photos"].Mode = pathselect.Mode{Name: pathselect.ModeMutable}

	rep, err := Build(t.Context(), p.s, p.cfg)
	if err != nil {
		t.Fatal(err)
	}

	if lines := WaitingLabels(rep.Volumes[0]); len(lines) != 0 {
		t.Errorf("lines = %q, want none", lines)
	}
}

func TestDeletionsWaitForNoMachineThatIsNoTarget(t *testing.T) {
	p := emptied(t, "nas")
	p.cfg.Volumes["photos"].SyncTo = nil

	rep, err := Build(t.Context(), p.s, p.cfg)
	if err != nil {
		t.Fatal(err)
	}

	if lines := WaitingLabels(rep.Volumes[0]); len(lines) != 0 {
		t.Errorf("lines = %q, want none", lines)
	}
}
