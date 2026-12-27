package agent

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

const (
	atVerify  = "/v1/sync/verify"
	atContent = "/v1/sync/content/"
	hubWork   = "work done on the hub"
)

// onHub queues what happens on the hub ahead of the next calls to path, one
// call each.
func (p *droppedPair) onHub(path string, events ...func()) {
	p.before = map[string][]func(){path: events}
}

func (p *droppedPair) hubWrites(t *testing.T, rel, content string) func() {
	return func() { writeTree(t, p.hubVol.Path, rel, content) }
}

func writeTree(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (p *droppedPair) laptopHas(t *testing.T, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		writeTree(t, p.laptopVol.Path, rel, content)
	}
	p.indexLaptop(t)
}

func (p *droppedPair) hubVolumeID(t *testing.T) int64 {
	t.Helper()
	v, err := p.hub.GetVolumeByName(context.Background(), p.hubVol.Name)
	if err != nil {
		t.Fatal(err)
	}
	return v.ID
}

// requireSenders asserts that the hub's file at rel is the sender's version,
// listed as the one live row there.
func (p *droppedPair) requireSenders(t *testing.T, rel, content string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(p.hubVol.Path, rel))
	if err != nil || string(got) != content {
		t.Errorf("the hub's %s = (%q, %v), want %q", rel, got, err, content)
	}
	row, err := p.hub.GetByPath(context.Background(), p.hubVolumeID(t), rel)
	sum := blake3.Sum256([]byte(content))
	if err != nil || row.Status != store.StatusPresent || !bytesEqual(row.Blake3, sum[:]) {
		t.Errorf("the hub lists %s as (%x, %q, %v), want %x present", rel, row.Blake3, row.Status, err, sum)
	}
}

// keptCopies returns what the hub's conflicts folder holds, by the path below
// its run folder, after asserting that each copy is listed with its content.
func (p *droppedPair) keptCopies(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	root := filepath.Join(p.hubVol.Path, ConflictsDirName)
	err := filepath.WalkDir(root, func(abs string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile(abs)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(p.hubVol.Path, abs)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		row, err := p.hub.GetByPath(context.Background(), p.hubVolumeID(t), rel)
		sum := blake3.Sum256(content)
		if err != nil || !bytesEqual(row.Blake3, sum[:]) {
			t.Errorf("the copy %s is listed as (%x, %v), want %x", rel, row.Blake3, err, sum)
		}
		_, below, _ := strings.Cut(strings.TrimPrefix(rel, ConflictsDirName+"/"), "/")
		out[below] = string(content)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return out
}

func (p *droppedPair) requireKept(t *testing.T, want ...string) {
	t.Helper()
	got := make([]string, 0, len(want))
	for _, content := range p.keptCopies(t) {
		got = append(got, content)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the kept copies hold %q, want %q", got, want)
	}
}

// requireNamed asserts that `squirrel conflicts` on the hub names exactly the
// paths, each with a preserved copy which is there.
func (p *droppedPair) requireNamed(t *testing.T, paths ...string) {
	t.Helper()
	latches, err := p.hub.ListContestedPaths(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var named []string
	for _, c := range latches {
		named = append(named, c.Path)
		if _, err := os.Stat(filepath.Join(p.hubVol.Path, c.PreservedAtPath)); c.PreservedAtPath == "" || err != nil {
			t.Errorf("%s names its copy at %q (%v)", c.Path, c.PreservedAtPath, err)
		}
	}
	if !slices.Equal(named, paths) {
		t.Errorf("contested = %q, want %q", named, paths)
	}
}

func (p *droppedPair) requireHubDigests(t *testing.T) {
	t.Helper()
	(&preStageFixture{store: p.hub, volID: p.hubVolumeID(t)}).requireDigestsKnown(t)
}

// TestHubEditOfAnArrivedFileIsKept pins that a file edited on the hub before
// the sync which brought it ends is kept as a conflict when verify has the
// sender send it again.
func TestHubEditOfAnArrivedFileIsKept(t *testing.T) {
	p := newDroppedPair(t)
	p.edit(t, firstVersion)
	p.onHub(atVerify, p.hubWrites(t, droppedPath, hubWork))

	p.pushOK(t)

	p.requireSenders(t, droppedPath, firstVersion)
	p.requireKept(t, hubWork)
	p.requireNamed(t, droppedPath)
	p.requireHubDigests(t)
}

// TestFileSavedBeforeItsUploadArrivesIsKept pins the same for a file which
// someone saves at a destination between the plan and the upload.
func TestFileSavedBeforeItsUploadArrivesIsKept(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.edit(t, secondVersion)
	p.onHub(atContent, p.hubWrites(t, droppedPath, hubWork))

	p.pushOK(t)

	p.requireSenders(t, droppedPath, secondVersion)
	p.requireInHistory(t, firstVersion)
	p.requireKept(t, hubWork)
	p.requireNamed(t, droppedPath)
	p.requireHubDigests(t)
}

// TestHubEditOfASecondPathWithTheSameContentIsKept covers one upload which
// serves two paths, of which the edited one is written second.
func TestHubEditOfASecondPathWithTheSameContentIsKept(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": firstVersion, "b/b.txt": firstVersion})
	p.onHub(atVerify, p.hubWrites(t, "b/b.txt", hubWork))

	p.pushOK(t)

	p.requireSenders(t, "a.txt", firstVersion)
	p.requireSenders(t, "b/b.txt", firstVersion)
	p.requireKept(t, hubWork)
	p.requireNamed(t, "b/b.txt")
	p.requireHubDigests(t)
}

// TestEveryHubEditOfOneSyncStays pins that a path which the plan already set
// aside, and which is edited again ahead of both checks, keeps every version.
func TestEveryHubEditOfOneSyncStays(t *testing.T) {
	p := newDroppedPair(t)
	p.hubWrites(t, droppedPath, "the hub's own")()
	p.indexHub(t)
	p.edit(t, firstVersion)
	p.onHub(atVerify, p.hubWrites(t, droppedPath, "first edit"), p.hubWrites(t, droppedPath, "second edit"))

	p.pushOK(t)

	p.requireSenders(t, droppedPath, firstVersion)
	p.requireKept(t, "the hub's own", "first edit", "second edit")
	p.requireNamed(t, droppedPath)
	p.requireHubDigests(t)
}

// TestResendOverAnUnchangedOrMissingFileKeepsNothing pins that sending content
// again, as for a file removed on the hub, raises no conflict.
func TestResendOverAnUnchangedOrMissingFileKeepsNothing(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": firstVersion, "b.txt": firstVersion})
	p.onHub(atVerify, func() {
		if err := os.Remove(filepath.Join(p.hubVol.Path, "b.txt")); err != nil {
			t.Fatal(err)
		}
	})

	p.pushOK(t)

	p.requireSenders(t, "a.txt", firstVersion)
	p.requireSenders(t, "b.txt", firstVersion)
	p.requireKept(t)
	p.requireNamed(t)
	p.requireHubDigests(t)
}

// TestCopyFromAnEditedFileIsNoConflict pins that the hub publishes no copy of a
// file which has other content than its index says.
func TestCopyFromAnEditedFileIsNoConflict(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.hubWrites(t, droppedPath, hubWork)()
	p.laptopHas(t, map[string]string{"copy.txt": firstVersion})

	p.pushOK(t)

	p.requireSenders(t, "copy.txt", firstVersion)
	p.requireKept(t)
	p.requireNamed(t)
	p.requireHubDigests(t)
}

// TestEndedRunKeepsTheHubEditInPlace pins that an upload of a run which was
// ended from outside fails and leaves the file on the hub as it is.
func TestEndedRunKeepsTheHubEditInPlace(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.edit(t, secondVersion)
	p.onHub(atVerify, func() {
		p.hubWrites(t, droppedPath, hubWork)()
		if _, err := p.hub.AbortRunningRuns(context.Background(), "ended by hand"); err != nil {
			t.Fatal(err)
		}
	})

	if rep, err := p.push(); err == nil {
		t.Errorf("sync = %q, want it to fail", rep.Status)
	}

	if got, err := os.ReadFile(filepath.Join(p.hubVol.Path, droppedPath)); err != nil || string(got) != hubWork {
		t.Errorf("the hub's file = (%q, %v), want the edit", got, err)
	}
	p.requireKept(t)
	p.requireHubDigests(t)
}

// TestEditKeptByASyncWhichFailsLeavesTheDigestsKnown pins that a sync which
// gives up after it kept an edit still fills the folder digests.
func TestEditKeptByASyncWhichFailsLeavesTheDigestsKnown(t *testing.T) {
	p := newDroppedPair(t)
	p.edit(t, firstVersion)
	p.onHub(atVerify, p.hubWrites(t, droppedPath, hubWork), func() { p.loseVerify.Store(true) })

	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}

	p.requireKept(t, hubWork)
	p.requireHubDigests(t)
}

// TestFileSavedWhereAVanishedOneWasSetAsideIsKept pins that a copy gets a name
// of its own where the plan's conflict has a row but no file.
func TestFileSavedWhereAVanishedOneWasSetAsideIsKept(t *testing.T) {
	p := newDroppedPair(t)
	p.hubWrites(t, droppedPath, "the hub's own")()
	p.indexHub(t)
	if err := os.Remove(filepath.Join(p.hubVol.Path, droppedPath)); err != nil {
		t.Fatal(err)
	}
	p.edit(t, firstVersion)
	p.onHub(atContent, p.hubWrites(t, droppedPath, hubWork))

	p.pushOK(t)

	p.requireSenders(t, droppedPath, firstVersion)
	got, err := filepath.Glob(filepath.Join(p.hubVol.Path, ConflictsDirName, "run-*", droppedPath+"~2"))
	if err != nil || len(got) != 1 {
		t.Fatalf("numbered copies = (%q, %v), want one", got, err)
	}
	if content, err := os.ReadFile(got[0]); err != nil || string(content) != hubWork {
		t.Errorf("the copy holds (%q, %v), want the saved file", content, err)
	}
}

// TestUploadsAtTheSameTimeKeepAnEditOnce pins that uploads which meet one edit
// together, as a repeated request does, preserve it and leave it preserved.
func TestUploadsAtTheSameTimeKeepAnEditOnce(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	content := []byte(firstVersion)
	sum := blake3.Sum256(content)
	sess := f.newSession()
	sess.dispositions["doc.md"] = &sessionEntry{disposition: syncproto.DispositionTransfer, blake3: sum[:], size: int64(len(content))}
	writeTree(t, f.vol.Path, "doc.md", hubWork)

	var uploads sync.WaitGroup
	for range 8 {
		uploads.Go(func() {
			err := f.router.materializeContent(ctx, sess, sum[:], []string{"doc.md"}, int64(len(content)), bytes.NewReader(content))
			if err != nil {
				t.Error(err)
			}
		})
	}
	uploads.Wait()

	copies, err := filepath.Glob(filepath.Join(f.vol.Path, ConflictsDirName, "run-*", "*"))
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = (%q, %v), want one", copies, err)
	}
	if got, err := os.ReadFile(copies[0]); err != nil || string(got) != hubWork {
		t.Errorf("the copy holds (%q, %v), want the edit", got, err)
	}
}

// TestUploadOverAnEditOnAnotherDeviceFails pins that an edit which cannot be
// moved to the conflicts folder ends the upload, and that the path, the folder
// and the index stay as they were.
func TestUploadOverAnEditOnAnotherDeviceFails(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	disk := otherDevice(t, f.vol.Path)
	if err := os.Symlink(disk, filepath.Join(f.vol.Path, "disk")); err != nil {
		t.Fatal(err)
	}
	content := []byte(firstVersion)
	sess := f.newSession()
	f.awaitContent(sess, "disk/a.bin", content)
	writeTree(t, disk, "a.bin", hubWork)
	place, calls := f.router.placeAt(ctx, sess, "disk/a.bin"), 0
	once := func(rename func() error) error {
		if calls++; calls > 1 {
			return errors.New("the upload copies its file over and tries again")
		}
		return place(rename)
	}

	err := streamToPath(filepath.Join(f.vol.Path, "disk/a.bin"), sess.incomingDir(), bytes.NewReader(content), blakeSum(content), int64(len(content)), 0, once)

	if err == nil || calls != 1 {
		t.Errorf("upload = %v after %d placements, want one which fails", err, calls)
	}
	if got, err := os.ReadFile(filepath.Join(disk, "a.bin")); err != nil || string(got) != hubWork {
		t.Errorf("the file = (%q, %v), want the edit", got, err)
	}
	if left, err := os.ReadDir(disk); err != nil || len(left) != 1 {
		t.Errorf("the folder holds %v (%v), want the file alone", left, err)
	}
	if frozen, err := f.store.ListContestedPaths(ctx); err != nil || len(frozen) != 0 {
		t.Errorf("contested = (%+v, %v), want none", frozen, err)
	}
}
