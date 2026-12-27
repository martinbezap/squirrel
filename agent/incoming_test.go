//go:build unix

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// call issues one JSON request against the routed handler.
func call(t *testing.T, srv *Server, urlPath string, body any) (int, string) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, urlPath, bytes.NewReader(encoded))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// startUpload sends the content of an upload through the returned writer, so a
// test decides how much of it arrives, and reports the reply's status.
func startUpload(t *testing.T, srv *Server, runID int64, content []byte) (*io.PipeWriter, <-chan int) {
	t.Helper()
	bodyReader, bodyWriter := io.Pipe()
	status := make(chan int, 1)
	req := httptest.NewRequest(http.MethodPut, syncproto.ContentPath(runID, blakeHex(content)), bodyReader)
	req.Header.Set("Authorization", "Bearer test-token")
	go func() {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		_ = bodyReader.Close()
		status <- rec.Code
	}()
	t.Cleanup(func() { _ = bodyWriter.Close() })
	return bodyWriter, status
}

// waitForPart waits until a file under root holds exactly part, the temporary
// file of a write in progress, and returns its path relative to root.
func waitForPart(t *testing.T, root string, part []byte) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var found string
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if got, err := os.ReadFile(path); err == nil && bytes.Equal(got, part) {
					found, _ = filepath.Rel(root, path)
				}
			}
			return nil
		})
		if found != "" {
			return filepath.ToSlash(found)
		}
	}
	t.Fatalf("no file under %s holds the part", root)
	return ""
}

func writeFiles(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, rel := range paths {
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("the user's own: "+rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *preStageFixture) indexedPaths(t *testing.T) []string {
	t.Helper()
	ctx := context.Background()
	rep, err := index.Index(ctx, f.store, f.vol.Path, index.Options{Name: f.vol.Name})
	if err != nil || rep.Errors != 0 {
		t.Fatalf("index = (%+v, %v)", rep, err)
	}
	present, err := f.store.ListPresentPathsUnder(ctx, f.volID)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(present))
}

// restart does what an agent start does to a store a killed agent left, and
// returns once the new agent answers.
func (f *preStageFixture) restart(t *testing.T) {
	t.Helper()
	f.srv.freeFolderLocks()
	if _, err := f.store.AbortRunningRuns(context.Background(), "killed"); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{Listen: "127.0.0.1:0", Token: "test-token", Version: "test", Live: f.srv.live}, f.store)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, ln) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

// TestKilledUploadLeavesNoFile pins that the part of an upload a killed agent
// was receiving is neither indexed nor left behind, while every file the user
// keeps under a similar name stays and is indexed.
func TestKilledUploadLeavesNoFile(t *testing.T) {
	f := newPreStageFixture(t)
	own := []string{
		".squirrel-incoming-mine",
		"sub/.squirrel-incoming-mine",
		".squirrel-staging/mine.txt",
		".squirrel-staging/incoming-9999/mine.txt",
		".squirrel-staging/incoming-" + strconv.FormatInt(f.localRun, 10) + "/mine.txt",
		"sub/.squirrel-staging/incoming-" + strconv.FormatInt(f.recvRun, 10) + "/mine.txt",
	}
	writeFiles(t, f.vol.Path, own...)
	slices.Sort(own)

	content := []byte("first half|second half")
	sess := f.newSession()
	f.awaitContent(sess, "sub/big.bin", content)
	f.router.storeSession(sess)
	body, _ := startUpload(t, f.srv, f.recvRun, content)
	if _, err := body.Write(content[:11]); err != nil {
		t.Fatal(err)
	}
	part := waitForPart(t, f.vol.Path, content[:11])

	if got := f.indexedPaths(t); !slices.Equal(got, own) {
		t.Errorf("indexed while the part lies at %s:\n got %q\nwant %q", part, got, own)
	}

	f.restart(t)
	if _, err := os.Lstat(filepath.Join(f.vol.Path, part)); !os.IsNotExist(err) {
		t.Errorf("part %s is left after a restart (stat: %v)", part, err)
	}
	if got := f.indexedPaths(t); !slices.Equal(got, own) {
		t.Errorf("indexed after a restart:\n got %q\nwant %q", got, own)
	}
	for _, rel := range own {
		if _, err := os.Stat(filepath.Join(f.vol.Path, rel)); err != nil {
			t.Errorf("the user's %s: %v", rel, err)
		}
	}
}

// pipeAt replaces the file at path with a named pipe, which a read of the file
// waits on until the returned end has sent the content and closed. That end
// reads too, so it can send before the reader has opened the pipe.
func pipeAt(t *testing.T, path string) *os.File {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	pipe, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pipe.Close() })
	return pipe
}

// TestKilledCopyLeavesNoFile covers the other write of a received file, the
// local copy of content the volume already holds.
func TestKilledCopyLeavesNoFile(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	content := []byte("first half|second half")
	f.seedIndexedFile(t, ctx, "source.bin", content)
	pipe := pipeAt(t, filepath.Join(f.vol.Path, "source.bin"))
	sess := f.newSession()
	sess.dedupStrategy = syncproto.DedupStrategyCopy
	f.router.storeSession(sess)
	planned := make(chan int, 1)
	go func() {
		code, _ := call(t, f.srv, "/v1/sync/plan", syncproto.PlanRequest{ReceiverRunID: f.recvRun, Entries: []syncproto.IndexEntry{
			{Path: "copy.bin", Blake3Hex: blakeHex(content), SizeBytes: int64(len(content)), MtimeNs: plannedMtimeNs},
		}})
		planned <- code
	}()
	if _, err := pipe.Write(content[:11]); err != nil {
		t.Fatal(err)
	}
	part := waitForPart(t, f.vol.Path, content[:11])
	if _, ok, err := index.ReceivedRun(ctx, f.store, f.volID, f.vol.Path, filepath.Join(f.vol.Path, filepath.Dir(part))); err != nil || !ok {
		t.Errorf("the copy's part lies at %s, outside the run's incoming folder (%v)", part, err)
	}
	if _, err := pipe.Write(content[11:]); err != nil {
		t.Fatal(err)
	}
	_ = pipe.Close()
	if code := <-planned; code != http.StatusOK {
		t.Fatalf("plan status = %d", code)
	}
}

// TestClosedSessionLeavesNoStagingFolder pins that a finished sync removes the
// folder it received in, whose presence every push of the volume warns about.
func TestClosedSessionLeavesNoStagingFolder(t *testing.T) {
	f := newPreStageFixture(t)
	content := []byte("delivered")
	sess := f.newSession()
	f.awaitContent(sess, "sub/a.txt", content)
	f.router.storeSession(sess)
	if code, body := putContent(t, f.srv, f.recvRun, blakeHex(content), content); code != http.StatusOK {
		t.Fatalf("upload = %d (%s)", code, body)
	}
	if code, body := call(t, f.srv, "/v1/sync/close", syncproto.CloseRequest{ReceiverRunID: f.recvRun, Status: store.RunStatusSuccess}); code != http.StatusOK {
		t.Fatalf("close = %d (%s)", code, body)
	}
	if _, err := os.Lstat(filepath.Join(f.vol.Path, ".squirrel-staging")); !os.IsNotExist(err) {
		t.Errorf(".squirrel-staging is left after the close (stat: %v)", err)
	}
}

// otherDevice returns a new folder on another file system than dir, and skips
// the test on a machine without one.
func otherDevice(t *testing.T, dir string) string {
	t.Helper()
	for _, candidate := range []string{"/dev/shm", "/tmp"} {
		there, err := os.MkdirTemp(candidate, "squirrel-device-*")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(there) })
		if same, err := sameDevice(dir, there); err == nil && !same {
			return there
		}
	}
	t.Skip("no second file system to write to")
	return ""
}

// TestUploadOntoAnotherDevice pins that a file still arrives where a rename
// from the incoming folder cannot reach, such as a disk mounted inside the
// volume, and that the part then lies beside it.
func TestUploadOntoAnotherDevice(t *testing.T) {
	f := newPreStageFixture(t)
	disk := otherDevice(t, f.vol.Path)
	if err := os.Symlink(disk, filepath.Join(f.vol.Path, "disk")); err != nil {
		t.Fatal(err)
	}
	content := []byte("first half|second half")
	sess := f.newSession()
	f.awaitContent(sess, "disk/a.bin", content)
	f.awaitContent(sess, "disk/b.bin", content)
	f.router.storeSession(sess)
	body, status := startUpload(t, f.srv, f.recvRun, content)
	if _, err := body.Write(content[:11]); err != nil {
		t.Fatal(err)
	}
	if part := waitForPart(t, disk, content[:11]); filepath.Dir(part) != "." {
		t.Errorf("part at %s, want it beside its destination", part)
	}
	if _, err := body.Write(content[11:]); err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if code := <-status; code != http.StatusOK {
		t.Fatalf("upload status = %d", code)
	}
	for _, name := range []string{"a.bin", "b.bin"} {
		if got, err := os.ReadFile(filepath.Join(disk, name)); err != nil || !bytes.Equal(got, content) {
			t.Errorf("%s = (%q, %v)", name, got, err)
		}
	}
}

// TestPublishTempAcrossDevices covers a rename the file system refuses though
// both folders report one device, as across two mounts of it.
func TestPublishTempAcrossDevices(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "part")
	if err := os.WriteFile(tmp, []byte("whole file"), 0o640); err != nil {
		t.Fatal(err)
	}
	there := otherDevice(t, filepath.Dir(tmp))
	dst := filepath.Join(there, "a.bin")
	if err := publishTemp(tmp, dst, plannedMtimeNs, func(rename func() error) error { return rename() }); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 || info.ModTime().UnixNano() != plannedMtimeNs {
		t.Errorf("mode, mtime = %v, %d", info.Mode().Perm(), info.ModTime().UnixNano())
	}
	entries, err := os.ReadDir(there)
	if err != nil || len(entries) != 1 {
		t.Errorf("destination folder holds %v (%v), want the file alone", entries, err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Errorf("temporary file is left (stat: %v)", err)
	}
}

// TestPublishTempReportsARenameIntoAFolderWhichIsGone pins that a publish which
// puts nothing in place fails.
func TestPublishTempReportsARenameIntoAFolderWhichIsGone(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "part")
	if err := os.WriteFile(tmp, []byte("whole file"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "gone", "a.bin")
	if err := publishTemp(tmp, dst, 0, func(rename func() error) error { return rename() }); err == nil {
		t.Error("the publish reports success")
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

// TestPublishTempCopiesOverOnlyForItsOwnRename pins that a placement which
// cannot move the file it found across devices ends the publish.
func TestPublishTempCopiesOverOnlyForItsOwnRename(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "part")
	if err := os.WriteFile(tmp, []byte("whole file"), 0o644); err != nil {
		t.Fatal(err)
	}
	crossed := os.Rename(tmp, filepath.Join(otherDevice(t, filepath.Dir(tmp)), "a.bin"))
	calls := 0

	err := publishTemp(tmp, filepath.Join(filepath.Dir(tmp), "a.bin"), 0, func(func() error) error {
		if calls++; calls > 1 {
			return errors.New("the publish copies the file over and tries again")
		}
		return crossed
	})

	if !errors.Is(err, crossed) || calls != 1 {
		t.Errorf("publish = %v after %d placements, want the one error", err, calls)
	}
}
