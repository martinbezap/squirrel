package sync

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// backedUpHub is a fleet whose hub pushes its folder to two destinations: "usb",
// a mirror, and "enc", an encrypted one.
type backedUpHub struct {
	*fleet
	laptop *machine
	cfg    *config.Config
	roots  map[string]string
}

var bothDestinations = []string{"usb", "enc"}

func setupBackedUpHub(t *testing.T, sftp bool) *backedUpHub {
	t.Helper()
	b := &backedUpHub{fleet: newFleet(t), roots: map[string]string{}}
	b.laptop = newMachine(t, b.fleet, "laptop")
	dir := t.TempDir()
	body := fmt.Sprintf("[volumes.pics]\npath = %q\nsync_to = [\"usb\", \"enc\"]\n", b.hub.vol.Path)
	if !sftp {
		body += "offload_requires = [\"usb\"]\n"
	}
	for name, format := range map[string]string{"usb": "mirror", "enc": "encrypted"} {
		b.roots[name] = filepath.Join(dir, name)
		if err := os.Mkdir(b.roots[name], 0o755); err != nil {
			t.Fatal(err)
		}
		where := fmt.Sprintf("type = \"local\"\nroot = %q\n", b.roots[name])
		if sftp {
			where = sftpSettings(t, b.roots[name], nil)
		}
		body += fmt.Sprintf("\n[destinations.%s]\n%sformat = %q\n", name, where, format)
	}
	b.cfg = loadTestConfig(t, filepath.Join(dir, "config.toml"), body)
	return b
}

// pushes indexes the hub and pushes its folder to both destinations.
func (b *backedUpHub) pushes(t *testing.T) {
	t.Helper()
	b.hub.index(t)
	for _, name := range bothDestinations {
		rep, err := b.push(name)
		if err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push to %s: status %q, %v, warnings %q", name, rep.Status, err, rep.Warnings)
		}
	}
}

func (b *backedUpHub) push(destination string) (Report, error) {
	pair := Pair{Volume: b.cfg.Volumes["pics"], Destination: b.cfg.Destinations[destination]}
	return RunPair(context.Background(), b.hub.store, pair, Options{Init: true})
}

// requireBackedUp requires that each destination has a record of exactly these
// bodies and others it was given, and that a verify pass finds what it records.
func (b *backedUpHub) requireBackedUp(t *testing.T, bodies ...string) {
	t.Helper()
	ctx := context.Background()
	for _, name := range bothDestinations {
		for _, body := range bodies {
			digest := blake3.Sum256([]byte(body))
			rows, err := b.hub.store.GetByBlake3(ctx, digest[:])
			if err != nil || len(rows) == 0 {
				t.Fatalf("the hub never had %q: %v", body, err)
			}
			id := rows[0].File.ContentID
			recorded, err := b.hub.store.ContentsRecordedOn(ctx, name, []int64{id})
			if err != nil || !recorded[id] {
				t.Errorf("%s has no copy of %q: %v", name, body, err)
			}
		}
		rep, err := VerifyRemote(ctx, b.hub.store, b.cfg.Destinations[name])
		if err != nil || !rep.Clean() {
			t.Errorf("verify %s: %v, %+v", name, err, rep)
		}
	}
}

func (b *backedUpHub) restores(t *testing.T, s *store.Store, destination, rel string) string {
	t.Helper()
	to := t.TempDir()
	_, err := Restore(context.Background(), s, b.cfg.Volumes["pics"], b.cfg.Destinations[destination],
		RestoreOptions{ToPath: to, Paths: []string{rel}})
	if err != nil {
		t.Fatalf("restore %s from %s: %v", rel, destination, err)
	}
	body, err := os.ReadFile(filepath.Join(to, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// storedFiles is every file below a destination root except squirrel's own
// records of runs, with its size.
func (b *backedUpHub) storedFiles(t *testing.T, destination string) map[string]int64 {
	t.Helper()
	got := map[string]int64{}
	root := b.roots[destination]
	err := filepath.WalkDir(root, func(abs string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil || strings.Contains(rel, IndexDirName) || strings.Contains(rel, "map-") || strings.Contains(rel, "/"+ManifestDirName+"/") {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = info.Size()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// addsAndDeletes has the laptop add a file and delete it again, and edit another
// three times, all between two pushes of the hub.
func (b *backedUpHub) addsAndDeletes(t *testing.T) {
	t.Helper()
	b.laptop.adds(t, "plan.txt", "first plan")
	b.laptop.syncs(t)
	b.pushes(t)
	b.laptop.adds(t, "notes/brief.txt", "made and deleted between two pushes")
	b.laptop.syncs(t)
	b.laptop.remove(t, "notes/brief.txt")
	b.laptop.syncs(t)
	for _, body := range []string{"second plan", "third plan!", "the fourth plan"} {
		b.laptop.adds(t, "plan.txt", body)
		b.laptop.syncs(t)
	}
}

// TestEveryVersionTheHubReceivedIsBackedUp: a push sends what the history holds
// and the destination lacks, and a file that was only there comes back by name.
func TestEveryVersionTheHubReceivedIsBackedUp(t *testing.T) {
	for name, sftp := range map[string]bool{"local": false, "sftp": true} {
		t.Run(name, func(t *testing.T) {
			b := setupBackedUpHub(t, sftp)
			b.addsAndDeletes(t)
			b.pushes(t)
			b.requireBackedUp(t, "made and deleted between two pushes", "first plan", "second plan", "third plan!", "the fourth plan")
			for _, destination := range bothDestinations {
				if got := b.restores(t, b.hub.store, destination, "notes/brief.txt"); got != "made and deleted between two pushes" {
					t.Errorf("from %s: %q", destination, got)
				}
			}

			other := newMachine(t, b.fleet, "other")
			other.syncs(t)
			other.requireFiles(t, map[string]string{"plan.txt": "the fourth plan"})

			before := map[string]map[string]int64{}
			for _, destination := range bothDestinations {
				before[destination] = b.storedFiles(t, destination)
			}
			b.laptop.remove(t, "plan.txt")
			b.laptop.syncs(t)
			b.pushes(t)
			for _, destination := range bothDestinations {
				if after := b.storedFiles(t, destination); !maps.Equal(after, before[destination]) {
					t.Errorf("%s stores a pushed file again after its deletion: %v, before %v", destination, after, before[destination])
				}
			}
		})
	}
}

// TestARestoreOfTheFolderLeavesTheHistoryOut: restoring everything brings back
// the files of the folder alone.
func TestARestoreOfTheFolderLeavesTheHistoryOut(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.addsAndDeletes(t)
	b.pushes(t)
	for _, destination := range bothDestinations {
		to := t.TempDir()
		if _, err := Restore(context.Background(), b.hub.store, b.cfg.Volumes["pics"], b.cfg.Destinations[destination], RestoreOptions{ToPath: to}); err != nil {
			t.Fatal(err)
		}
		(&machine{vol: &config.Volume{Path: to}}).requireFiles(t, map[string]string{"plan.txt": "the fourth plan"})
	}
}

// TestAFileOnlyInTheHistoryComesBackFromAnInstalledIndex: the hub's folder and
// index are gone, and the index that takes their place no longer knows what was
// deleted on purpose.
func TestAFileOnlyInTheHistoryComesBackFromAnInstalledIndex(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.addsAndDeletes(t)
	b.pushes(t)
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := b.hub.store.Backup(t.Context(), backup); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(t.TempDir(), "installed.db")
	if _, err := store.PrepareSnapshotInstall(t.Context(), backup, installed, "test"); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := os.RemoveAll(b.hub.vol.Path); err != nil {
		t.Fatal(err)
	}
	for _, destination := range bothDestinations {
		if got := b.restores(t, s, destination, "notes/brief.txt"); got != "made and deleted between two pushes" {
			t.Errorf("from %s: %q", destination, got)
		}
	}
}

// TestTheHistoryMovesNoOffloadEvidence: the vector a push advances covers the
// files of the folder alone, so a newer file that went to the history adds none.
func TestTheHistoryMovesNoOffloadEvidence(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.laptop.adds(t, "kept.txt", "kept")
	b.laptop.syncs(t)
	b.pushes(t)
	vector := func() []string {
		var out []string
		for _, destination := range bothDestinations {
			rows, err := b.hub.store.ListDestinationRunIDs(context.Background(), b.hub.volumeID(t), destination)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				out = append(out, fmt.Sprintf("%s node %d run %d", r.Destination, r.OriginNodeID, r.OriginRunID))
			}
		}
		slices.Sort(out)
		return out
	}
	before := vector()
	b.laptop.adds(t, "brief.txt", "brief")
	b.laptop.syncs(t)
	b.laptop.remove(t, "brief.txt")
	b.laptop.syncs(t)
	b.pushes(t)
	b.requireBackedUp(t, "brief")
	if after := vector(); !slices.Equal(after, before) {
		t.Errorf("the history moved the vector from %q to %q", before, after)
	}
}

// TestOffloadWaitsForAPushForAContentTheHistorySent: put back, the content has a
// copy on the destination, and offload still waits for a push that started with
// the file in the folder.
func TestOffloadWaitsForAPushForAContentTheHistorySent(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.laptop.adds(t, "brief.txt", "brief")
	b.laptop.syncs(t)
	b.laptop.remove(t, "brief.txt")
	b.laptop.syncs(t)
	b.laptop.adds(t, "kept.txt", "kept")
	b.laptop.syncs(t)
	b.pushes(t)
	b.hub.adds(t, "again.txt", "brief")
	free := func() int {
		t.Helper()
		freed, err := offload.Offload(t.Context(), b.hub.store, b.hub.vol.Path, offload.Options{
			Name: "pics", Paths: []string{"again.txt"}, Require: []string{"usb"},
			RequireDests: map[string]*config.Destination{"usb": b.cfg.Destinations["usb"]},
			Looks:        looking(map[string]*config.Destination{"usb": b.cfg.Destinations["usb"]}, b.hub.vol.Path),
		})
		if err != nil {
			t.Fatal(err)
		}
		return freed.Offloaded
	}
	if n := free(); n != 0 {
		t.Errorf("offload freed %d file(s) that no push of the folder has had", n)
	}
	b.pushes(t)
	if n := free(); n != 1 {
		t.Errorf("after a push offload freed %d file(s), want 1", n)
	}
}

// historyFiles writes files into the history of the hub and lists them.
func (b *backedUpHub) historyFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		b.hub.write(t, HistoryDirName+"/run-900/"+rel, body)
	}
	b.hub.index(t)
}

// TestStatusCountsAHistoryTheDestinationLacks: a destination that a file is
// durable on is not while a version in the history is not there.
func TestStatusCountsAHistoryTheDestinationLacks(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.hub.adds(t, "a.txt", "alpha")
	b.pushes(t)
	require := func(want status.Durable) {
		t.Helper()
		report, err := status.Build(t.Context(), b.hub.store, b.cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range report.Volumes[0].Targets {
			if target.Durability != nil && target.Durability.Durable != want {
				t.Errorf("%s: durable = %q, want %q", target.Name, target.Durability.Durable, want)
			}
		}
		for _, place := range report.Volumes[0].Fleet {
			if missing := want == status.DurableNo; (place.Missing > 0) != missing {
				t.Errorf("%s: %d missing, want some: %v", place.Name, place.Missing, missing)
			}
		}
	}
	require(status.DurableYes)
	b.historyFiles(t, map[string]string{"old.txt": "an old version"})
	require(status.DurableNo)
	b.pushes(t)
	require(status.DurableYes)
}

// TestAHistoryFileGoneOrChangedByHandStopsNoPush: the push sends what is still
// there and names the rest.
func TestAHistoryFileGoneOrChangedByHandStopsNoPush(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.historyFiles(t, map[string]string{"gone.txt": "gone", "changed.txt": "changed", "twice.txt": "twice", "twice-more.txt": "twice"})
	run := HistoryDirName + "/run-900/"
	b.hub.remove(t, run+"gone.txt")
	b.hub.remove(t, run+"twice-more.txt")
	b.hub.write(t, run+"changed.txt", "CHANGED")
	for _, destination := range bothDestinations {
		rep, err := b.push(destination)
		if err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push to %s: status %q, %v", destination, rep.Status, err)
		}
		if !slices.ContainsFunc(rep.Warnings, func(w string) bool { return strings.HasPrefix(w, "2 version(s) of the history are gone or changed") }) {
			t.Errorf("warnings of %s: %q", destination, rep.Warnings)
		}
	}
	b.requireBackedUp(t, "twice")
	b.pushes(t)
	b.requireBackedUp(t, "twice", "CHANGED")
}

// TestALostHistoryCopyIsFoundByVerify: a mirror gets it back with the next push,
// and an encrypted destination refuses pushes, as for any file it lost.
func TestALostHistoryCopyIsFoundByVerify(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.hub.adds(t, "a.txt", "alpha")
	b.historyFiles(t, map[string]string{"old.txt": "an old version"})
	b.pushes(t)
	old := filepath.Join(b.roots["usb"], "pics", HistoryDirName, "run-900", "old.txt")
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyRemote(context.Background(), b.hub.store, b.cfg.Destinations["usb"])
	if err != nil || rep.Clean() || len(rep.PathsMissing) != 1 {
		t.Fatalf("verify: %v, %+v", err, rep)
	}
	b.pushes(t)
	if body, err := os.ReadFile(old); err != nil || string(body) != "an old version" {
		t.Errorf("after the next push: %q, %v", body, err)
	}

	err = filepath.WalkDir(filepath.Join(b.roots["enc"], PacksDirName), func(abs string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), "map-") {
			return err
		}
		return os.Remove(abs)
	})
	if err != nil {
		t.Fatal(err)
	}
	b.hub.remove(t, "a.txt")
	b.hub.index(t)
	if _, err := b.push("enc"); err == nil {
		t.Error("a push went on over a destination that lost a version of the history")
	}
}

// TestAPushKilledWhileItSendsTheHistoryIsFinishedByTheNext, at every call of a
// mirror push.
func TestAPushKilledWhileItSendsTheHistoryIsFinishedByTheNext(t *testing.T) {
	for i := 0; ; i++ {
		f := setupMirrorFixture(t)
		f.oneAtATime()
		f.write(t, "a.txt", "alpha")
		f.index(t)
		f.mustPush(t)
		f.write(t, HistoryDirName+"/run-900/dir/old.txt", "an old version")
		f.index(t)
		died := false
		crash := crashAtCall(i)
		_, _ = f.pushCrashing(t, func(c transportCall) bool {
			hit := crash(c)
			died = died || hit
			return hit
		}, crashAfter)
		f.mustPush(t)
		if got := f.readDest(t, HistoryDirName+"/run-900/dir/old.txt"); got != "an old version" {
			t.Fatalf("killed at call %d: the copy holds %q", i, got)
		}
		if got := f.rowsAt(t, HistoryDirName+"/run-900/dir/old.txt"); len(got) != 1 {
			t.Fatalf("killed at call %d: records %q", i, got)
		}
		if !died {
			return
		}
	}
}

// TestAMirrorKeepsWhatItAlreadyHasAtAHistoryName: an index older than the mirror
// sends a version to a name that is taken there.
func TestAMirrorKeepsWhatItAlreadyHasAtAHistoryName(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	name := HistoryDirName + "/run-900/old.txt"
	if err := os.MkdirAll(filepath.Dir(f.dest(name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.dest(name), []byte("sent after the index was copied"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.write(t, name, "an old version")
	f.index(t)
	rep := f.mustPush(t)
	if got := f.readDest(t, name); got != "an old version" {
		t.Errorf("the copy holds %q", got)
	}
	moved := fmt.Sprintf("%s/run-%d/%s", HistoryDirName, rep.RunID, name)
	if got := f.readDest(t, moved); got != "sent after the index was copied" {
		t.Errorf("what was there holds %q", got)
	}
}

// TestAnOlderIndexSendsTheHistoryAgainWithoutAnError: the copy of the index does
// not know what a later push put on the destinations.
func TestAnOlderIndexSendsTheHistoryAgainWithoutAnError(t *testing.T) {
	b := setupBackedUpHub(t, false)
	b.hub.adds(t, "a.txt", "alpha")
	b.pushes(t)
	b.historyFiles(t, map[string]string{"old.txt": "an old version"})
	older := filepath.Join(t.TempDir(), "older.db")
	if err := b.hub.store.Backup(t.Context(), older); err != nil {
		t.Fatal(err)
	}
	b.pushes(t)
	installed := filepath.Join(t.TempDir(), "installed.db")
	if _, err := store.PrepareSnapshotInstall(t.Context(), older, installed, "test"); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	b.hub.store = s
	b.pushes(t)
	b.requireBackedUp(t, "alpha", "an old version")
	b.pushes(t)
}
