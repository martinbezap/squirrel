package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/store/storetest"
	squirrelsync "github.com/mbertschler/squirrel/sync"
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

func (p *droppedPair) hubWrites(t *testing.T, rel string) func() {
	return func() { writeTree(t, p.hubVol.Path, rel, hubWork) }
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

func (p *droppedPair) requireHubDigests(t *testing.T) {
	t.Helper()
	(&preStageFixture{store: p.hub, volID: p.hubVolumeID(t)}).requireDigestsKnown(t)
}

// requireRefused requires that the hub's file at rel stayed, is listed, and that
// the sync says so.
func (p *droppedPair) requireRefused(t *testing.T, rep squirrelsync.Report, err error, rel string) {
	t.Helper()
	if err != nil || rep.Status != store.RunStatusPartial {
		t.Errorf("sync = (%s, %v), want partial", rep.Status, err)
	}
	if failed := failedObjects(rep); !slices.Equal(failed, []string{rel}) {
		t.Errorf("failed = %q, want %s alone", failed, rel)
	}
	p.requireSenders(t, rel, hubWork)
	p.requireMadeOnHub(t, rel)
	p.requireHubDigests(t)
}

// requireMadeOnHub requires that no other machine counts as the origin of the
// hub's file at rel: the hub's own offload would trust that machine's syncs for it.
func (p *droppedPair) requireMadeOnHub(t *testing.T, rel string) {
	t.Helper()
	if row, err := p.hub.GetByPath(t.Context(), p.hubVolumeID(t), rel); err != nil || row.OriginNodeID.Valid {
		t.Errorf("%s comes from machine %v, %v, want none", rel, row.OriginNodeID, err)
	}
}

// TestHubEditOfAnArrivedFileIsKept: a file edited on the hub before the sync which
// brought it ends stays when verify has the sender send it again, and the next
// sync brings the edit.
func TestHubEditOfAnArrivedFileIsKept(t *testing.T) {
	p := newDroppedPair(t)
	p.edit(t, firstVersion)
	p.onHub(atVerify, p.hubWrites(t, droppedPath))

	rep, err := p.push()

	p.requireRefused(t, rep, err, droppedPath)
	p.pushOK(t)
	requireContent(t, filepath.Join(p.laptopVol.Path, droppedPath), hubWork)
}

// TestFileSavedBeforeItsUploadArrivesIsKept is the same for a file which someone
// saves at a destination between the plan and the upload. The next sync keeps
// both versions.
func TestFileSavedBeforeItsUploadArrivesIsKept(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.edit(t, secondVersion)
	p.onHub(atContent, p.hubWrites(t, droppedPath))

	rep, err := p.push()

	p.requireRefused(t, rep, err, droppedPath)
	p.requireInHistory(t, firstVersion)
	if rep, err = p.push(); err != nil {
		t.Fatal(err)
	}
	p.requireConflict(t, rep, hubWork, secondVersion)
}

// TestHubEditOfASecondPathWithTheSameContentIsKept covers one upload which
// serves two paths, of which the edited one is written second.
func TestHubEditOfASecondPathWithTheSameContentIsKept(t *testing.T) {
	p := newDroppedPair(t)
	p.laptopHas(t, map[string]string{"a.txt": firstVersion, "b/b.txt": firstVersion})
	p.onHub(atVerify, p.hubWrites(t, "b/b.txt"))

	rep, err := p.push()

	p.requireRefused(t, rep, err, "b/b.txt")
	p.requireSenders(t, "a.txt", firstVersion)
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
	p.requireHubDigests(t)
}

// TestFileCopiedByHandAheadOfItsUploadGetsTheSendersTime pins that a file which
// holds the sender's content when its upload arrives ends with the time the hub
// lists, at both paths which the one upload serves.
func TestFileCopiedByHandAheadOfItsUploadGetsTheSendersTime(t *testing.T) {
	p := newDroppedPair(t)
	paths := []string{"a.txt", "b/b.txt"}
	p.laptopHas(t, map[string]string{paths[0]: firstVersion, paths[1]: firstVersion})
	p.onHub(atContent, func() {
		for _, rel := range paths {
			writeTree(t, p.hubVol.Path, rel, firstVersion)
			earlier := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(p.hubVol.Path, rel), earlier, earlier); err != nil {
				t.Error(err)
			}
		}
	})

	p.pushOK(t)

	for _, rel := range paths {
		p.requireSenders(t, rel, firstVersion)
		info, err := os.Stat(filepath.Join(p.hubVol.Path, rel))
		if err != nil {
			t.Fatal(err)
		}
		row, err := p.hub.GetByPath(context.Background(), p.hubVolumeID(t), rel)
		if err != nil || row.MtimeNs != info.ModTime().UnixNano() {
			t.Errorf("%s has the time %d, the hub lists %d (%v)", rel, info.ModTime().UnixNano(), row.MtimeNs, err)
		}
	}
}

// TestEditDuringTheHashIsKept pins that a file with the sender's content which is
// written to while the hub hashes it is not replaced for its old content.
func TestEditDuringTheHashIsKept(t *testing.T) {
	f := newPreStageFixture(t)
	content := bytes.Repeat([]byte("x"), 64<<20)
	sess := f.newSession()
	f.awaitContent(sess, "big.bin", content)
	abs, upload := filepath.Join(f.vol.Path, "big.bin"), filepath.Join(t.TempDir(), "upload")
	for _, path := range []string{abs, upload} {
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	edited := make(chan error, 1)
	go func() {
		time.Sleep(5 * time.Millisecond)
		file, err := os.OpenFile(abs, os.O_WRONLY, 0)
		if err == nil {
			_, err = file.WriteAt([]byte(hubWork), 0)
			err = errors.Join(err, file.Close())
		}
		edited <- err
	}()

	err := f.router.placeAt(context.Background(), sess, "big.bin")(func() error { return os.Rename(upload, abs) })
	if editErr := <-edited; editErr != nil || err != nil && !errors.Is(err, errTakenHere) {
		t.Fatal(editErr, err)
	}

	if got, err := os.ReadFile(abs); err != nil || !bytes.HasPrefix(got, []byte(hubWork)) {
		t.Errorf("the file starts with %q (%v), want the edit", got[:min(len(got), len(hubWork))], err)
	}
}

// TestCopyFromAnEditedFileIsNoConflict pins that the hub publishes no copy of a
// file which has other content than its index says.
func TestCopyFromAnEditedFileIsNoConflict(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.hubWrites(t, droppedPath)()
	p.laptopHas(t, map[string]string{"copy.txt": firstVersion})

	p.pushOK(t)

	p.requireSenders(t, "copy.txt", firstVersion)
	p.requireHubDigests(t)
}

// TestEndedRunKeepsTheHubEditInPlace pins that an upload of a run which was
// ended from outside fails and leaves the file on the hub as it is.
func TestEndedRunKeepsTheHubEditInPlace(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.edit(t, secondVersion)
	p.onHub(atVerify, func() {
		p.hubWrites(t, droppedPath)()
		if err := storetest.EndRunningRuns(context.Background(), p.hub); err != nil {
			t.Fatal(err)
		}
	})

	if rep, err := p.push(); err == nil {
		t.Errorf("sync = %q, want it to fail", rep.Status)
	}

	if got, err := os.ReadFile(filepath.Join(p.hubVol.Path, droppedPath)); err != nil || string(got) != hubWork {
		t.Errorf("the hub's file = (%q, %v), want the edit", got, err)
	}
	p.requireHubDigests(t)
}

// TestEditKeptByASyncWhichFailsLeavesTheDigestsKnown pins that a sync which
// gives up after it kept an edit still fills the folder digests.
func TestEditKeptByASyncWhichFailsLeavesTheDigestsKnown(t *testing.T) {
	p := newDroppedPair(t)
	p.edit(t, firstVersion)
	p.onHub(atVerify, p.hubWrites(t, droppedPath), func() { p.loseVerify.Store(true) })

	if _, err := p.push(); err == nil {
		t.Fatal("the sync went through a lost connection")
	}

	p.requireSenders(t, droppedPath, hubWork)
	p.requireHubDigests(t)
}

// TestUploadsAtTheSameTimeLeaveAnEdit pins that uploads which meet one edit
// together, as a repeated request does, are all refused.
func TestUploadsAtTheSameTimeLeaveAnEdit(t *testing.T) {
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
			if !errors.Is(err, errTakenHere) {
				t.Errorf("upload = %v, want it refused", err)
			}
		})
	}
	uploads.Wait()

	requireContent(t, filepath.Join(f.vol.Path, "doc.md"), hubWork)
}
