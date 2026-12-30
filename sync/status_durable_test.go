package sync

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// durableOn is what status reads in the DURABLE column of the machine's one
// volume and target.
func durableOn(t *testing.T, s *store.Store, cfg *config.Config) string {
	t.Helper()
	rep, err := status.Build(context.Background(), s, cfg)
	if err != nil {
		t.Fatalf("status.Build: %v", err)
	}
	return status.DurableLabel(rep.Volumes[0].Targets[0])
}

// TestDurableCountsFilesFromAnotherMachine: a hub's DURABLE answers for the
// files a laptop sent it, which offload on the hub frees or keeps.
func TestDurableCountsFilesFromAnotherMachine(t *testing.T) {
	p := setupPeerWord(t)
	p.nasVol.OffloadRequires = []string{"offsite"}
	cfg := &config.Config{
		Path:         filepath.Join(t.TempDir(), "config.toml"),
		Volumes:      map[string]*config.Volume{"pics": p.nasVol},
		Destinations: map[string]*config.Destination{"offsite": p.offsite},
	}
	writeTestKey(t, cfg.Path)
	recordKitCheck(t, p.nas, []byte(testKeyText))
	p.lapAdds(t, "a.txt", "a photo")
	if got := durableOn(t, p.nas, cfg); got != "no" {
		t.Errorf("before the hub's push DURABLE = %q, want no", got)
	}

	p.nasPushes(t)
	if got := durableOn(t, p.nas, cfg); got != "yes" {
		t.Errorf("after the hub's push DURABLE = %q, want yes", got)
	}

	p.lapAdds(t, "b.txt", "another photo")
	if got := durableOn(t, p.nas, cfg); got != "no" {
		t.Errorf("with a file that arrived since DURABLE = %q, want no", got)
	}
}

// TestDurableSaysNoForAFileThatArrivedDuringAPush: the push covers the run the
// file came from and started before the file was here.
func TestDurableSaysNoForAFileThatArrivedDuringAPush(t *testing.T) {
	o := overlapToDisk(t, mirrorLayout)
	cfg := &config.Config{
		Path:         filepath.Join(t.TempDir(), "config.toml"),
		Volumes:      map[string]*config.Volume{"pics": o.lapVol},
		Destinations: map[string]*config.Destination{"offsite": o.offsite},
	}
	o.lapWrites(t, "own.jpg", "own photo")
	o.push(t)
	o.arriveDuringPush(t)
	if got := durableOn(t, o.lap, cfg); got != "no" {
		t.Errorf("after the push the file arrived during DURABLE = %q, want no", got)
	}

	o.push(t)
	if got := durableOn(t, o.lap, cfg); got != "yes" {
		t.Errorf("after the next push DURABLE = %q, want yes", got)
	}
}
