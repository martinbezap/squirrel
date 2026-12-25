package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// TestOffloadKeepsFileAfterAnInboundPush: a file that came back on the laptop
// since its last push to nas stays on disk after nas, which lost its copy,
// pushes the volume to the laptop.
func TestOffloadKeepsFileAfterAnInboundPush(t *testing.T) {
	p := setupPeerWord(t)
	p.lapVol.OffloadRequires = []string{"nas"}
	lapNode := serveNode(t, "lap", p.lap, &config.Config{
		Volumes: map[string]*config.Volume{"pics": p.lapVol},
	})
	p.lapAdds(t, "a.txt", "a photo")
	removeAndIndex(t, p.lap, p.lapVol, "a.txt")
	if err := os.WriteFile(filepath.Join(p.lapVol.Path, "a.txt"), []byte("a photo"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPics(t, p.lap, p.lapVol)
	p.requireKept(t, "a.txt")

	removeAndIndex(t, p.nas, p.nasVol, "a.txt")
	rep, err := SyncNode(context.Background(), p.nas, p.nasVol, lapNode, Options{})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync nas to lap: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}

	p.requireKept(t, "a.txt")
}
