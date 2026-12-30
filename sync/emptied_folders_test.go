package sync

import (
	"os"
	"testing"

	"github.com/mbertschler/squirrel/pathselect"
)

// TestAnEmptiedFolderGoesWithItsDSStore, on the hub and on the other machine,
// after a deletion and after a rename. A folder with anything more in it stays.
func TestAnEmptiedFolderGoesWithItsDSStore(t *testing.T) {
	f, laptop, desktop := pair(t)
	others := []*machine{f.hub, desktop}
	for _, rel := range []string{"trips/2026/cat.jpg", "scans/bill.pdf", "kept/one", "kept/two", "photos/dog.jpg"} {
		laptop.write(t, rel, "content of "+rel)
	}
	laptop.syncs(t)
	desktop.syncs(t)
	views := []string{"trips/.DS_Store", "trips/2026/.DS_Store", "scans/.DS_Store", "kept/.DS_Store", "photos/.DS_Store"}
	for _, m := range others {
		m.vol.Ignored = pathselect.Names{".DS_Store", "Thumbs.db"}
		for _, rel := range append(views, "photos/Thumbs.db") {
			m.write(t, rel, "a view")
		}
	}
	for _, rel := range []string{"trips/2026/cat.jpg", "kept/one", "photos/dog.jpg"} {
		laptop.remove(t, rel)
	}
	if err := os.Rename(laptop.path("scans"), laptop.path("receipts")); err != nil {
		t.Fatal(err)
	}

	laptop.syncs(t)
	desktop.syncs(t)

	for _, m := range others {
		m.requireNothing(t, "trips")
		m.requireNothing(t, "scans")
		for _, rel := range []string{"receipts/bill.pdf", "kept/two", "kept/.DS_Store", "photos/.DS_Store", "photos/Thumbs.db"} {
			if _, err := os.Lstat(m.path(rel)); err != nil {
				t.Errorf("%s: %v", rel, err)
			}
		}
	}
}

// TestAMachineThatSyncsDSStoreKeepsItsFolder: where the name is not ignored, the
// file is one like any other.
func TestAMachineThatSyncsDSStoreKeepsItsFolder(t *testing.T) {
	f, laptop, desktop := pair(t)
	for _, m := range []*machine{f.hub, laptop, desktop} {
		m.vol.Ignored = nil
	}
	laptop.write(t, "trips/.DS_Store", "a view")
	laptop.write(t, "trips/cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.syncs(t)
	laptop.remove(t, "trips/cat.jpg")

	laptop.syncs(t)
	desktop.syncs(t)

	requireEverywhere(t, map[string]string{"plan.txt": "plan", "trips/.DS_Store": "a view"}, f.hub, laptop, desktop)
}
