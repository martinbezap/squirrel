package status

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// TestASideFileIsMissingOnABackupAlone: a -wal and a -shm file which changed
// since the last syncs, as at every close of a database on a Mac, never travel
// to a machine.
func TestASideFileIsMissingOnABackupAlone(t *testing.T) {
	s := setupStore(t)
	ctx := context.Background()
	root, idx := indexTree(t, s, "photos")
	v, _ := s.GetVolumeByName(ctx, "photos")
	self, _ := s.GetSelfNode(ctx)
	for target, method := range map[string]string{"hub": store.VerifyMethodPeer, "usb": store.VerifyMethodPresenceSize} {
		if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, target, self.ID, idx.RunID, method, false); err != nil {
			t.Fatalf("seed vector: %v", err)
		}
	}
	recordPeerSync(t, s, v.ID, "hub")
	recordSuccessfulSync(t, s, v.ID, "usb")
	for name, body := range map[string]string{"a.txt-wal": "", "a.txt-shm": "shared memory"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := index.Index(ctx, s, root, index.Options{Name: "photos"}); err != nil {
		t.Fatal(err)
	}

	rep, err := Build(ctx, s, cfgFor("photos", root, []string{"hub", "usb"}, []string{"hub"}, []string{"usb"}, []string{"hub"}))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	vs := rep.Volumes[0]
	missing := map[string]int{}
	for _, place := range vs.Fleet {
		missing[place.Name] = place.Missing
	}
	if missing["hub"] != 0 || missing["usb"] != 2 {
		t.Errorf("missing = %v, want none on the hub and both on the backup", missing)
	}
	if hub := vs.Targets[0]; hub.Name != "hub" || hub.Durability.Durable != DurableYes {
		t.Errorf("hub = %+v, want durable", hub.Durability)
	}
	if vs.Offload.PresentFiles != 3 || vs.Offload.OffloadableFiles != 3 {
		t.Errorf("offload = %+v, want the three files without the side files", vs.Offload)
	}
}
