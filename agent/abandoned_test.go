//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// testSilenceLimit stands in for the hour a session may stay silent.
const testSilenceLimit = 500 * time.Millisecond

// begin opens a session over the routed handler, as peerA does.
func (f *preStageFixture) begin(t *testing.T) int64 {
	t.Helper()
	code, body := call(t, f.srv, "/v1/sync/begin", syncproto.BeginRequest{
		Volume: f.vol.Name, InitiatorNodeName: "peerA", InitiatorRunID: 100,
		ProtocolVersion: syncproto.ProtocolVersionInlineTransfer,
	})
	if code != http.StatusOK {
		t.Fatalf("begin = %d (%s)", code, body)
	}
	var resp syncproto.BeginResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.ReceiverRunID
}

// plan declares one new file per path, holding the path's own name.
func (f *preStageFixture) plan(t *testing.T, runID int64, paths ...string) {
	t.Helper()
	req := syncproto.PlanRequest{ReceiverRunID: runID}
	for _, p := range paths {
		req.Entries = append(req.Entries, syncproto.IndexEntry{
			Path: p, Blake3Hex: blakeHex([]byte(p)), SizeBytes: int64(len(p)), MtimeNs: plannedMtimeNs,
		})
	}
	if code, body := call(t, f.srv, "/v1/sync/plan", req); code != http.StatusOK {
		t.Fatalf("plan = %d (%s)", code, body)
	}
}

func (f *preStageFixture) hasSession(runID int64) bool {
	f.router.mu.Lock()
	defer f.router.mu.Unlock()
	_, ok := f.router.sessions[runID]
	return ok
}

func (f *preStageFixture) requireFolderFree(t *testing.T) {
	t.Helper()
	if !f.router.acquireVolumeLock(f.volID) {
		t.Fatal("the folder is still locked")
	}
	f.router.releaseVolumeLock(f.volID)
}

func (f *preStageFixture) run(t *testing.T, id int64) store.Run {
	t.Helper()
	run, err := f.store.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// endAfterSilence lets the session stay silent past the limit and sweeps.
func (f *preStageFixture) endAfterSilence(t *testing.T) {
	t.Helper()
	f.router.silenceLimit = time.Nanosecond
	time.Sleep(time.Millisecond)
	f.router.endAbandonedSessions(context.Background())
}

func filesUnder(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestAbandonedSessionEnds pins that a session whose sender is gone ends as a
// failed run which keeps what arrived, and that the folder is free again.
func TestAbandonedSessionEnds(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	runID := f.begin(t)
	f.plan(t, runID, "arrived.txt", "never.txt")
	if code, body := putContent(t, f.srv, runID, blakeHex([]byte("arrived.txt")), []byte("arrived.txt")); code != http.StatusOK {
		t.Fatalf("upload = %d (%s)", code, body)
	}

	f.router.endAbandonedSessions(ctx)
	if !f.hasSession(runID) {
		t.Fatal("a session inside the limit was ended")
	}
	f.endAfterSilence(t)

	run := f.run(t, runID)
	if run.Status != store.RunStatusFailed || !strings.Contains(run.Error.String, "no call from peerA") {
		t.Errorf("run = %q (%q), want failed with the reason", run.Status, run.Error.String)
	}
	if _, err := f.store.GetByPath(ctx, f.volID, "arrived.txt"); err != nil {
		t.Errorf("arrived.txt has no row: %v", err)
	}
	if _, err := f.store.GetByPath(ctx, f.volID, "never.txt"); !store.IsNotFound(err) {
		t.Errorf("never.txt has a row: %v", err)
	}
	f.requireFolderFree(t)
	if again := f.begin(t); again == runID {
		t.Errorf("the next sync reuses run %d", again)
	}
}

// TestEndedSessionRefusesLateCalls pins that a sender that turns up after all
// gets a 404 for every call, and that none of them writes.
func TestEndedSessionRefusesLateCalls(t *testing.T) {
	f := newPreStageFixture(t)
	runID := f.begin(t)
	f.plan(t, runID, "late.txt")
	f.endAfterSilence(t)
	before := filesUnder(t, f.vol.Path)

	calls := map[string]any{
		"/v1/sync/plan-folders": syncproto.PlanFoldersRequest{ReceiverRunID: runID, Paths: []string{""}},
		"/v1/sync/plan": syncproto.PlanRequest{ReceiverRunID: runID, Entries: []syncproto.IndexEntry{
			{Path: "other.txt", Blake3Hex: blakeHex([]byte("x")), SizeBytes: 1},
		}},
		"/v1/sync/verify": syncproto.VerifyRequest{ReceiverRunID: runID},
		"/v1/sync/close":  syncproto.CloseRequest{ReceiverRunID: runID, Status: store.RunStatusSuccess},
	}
	for urlPath, body := range calls {
		if code, reply := call(t, f.srv, urlPath, body); code != http.StatusNotFound {
			t.Errorf("late %s = %d (%s), want 404", urlPath, code, reply)
		}
	}
	if code, reply := putContent(t, f.srv, runID, blakeHex([]byte("late.txt")), []byte("late.txt")); code != http.StatusNotFound {
		t.Errorf("late upload = %d (%s), want 404", code, reply)
	}
	if after := filesUnder(t, f.vol.Path); !slices.Equal(before, after) {
		t.Errorf("late calls changed the folder: %q, then %q", before, after)
	}
	if run := f.run(t, runID); run.Status != store.RunStatusFailed || run.FileCount != 0 {
		t.Errorf("run = %q with %d files, want it failed and empty", run.Status, run.FileCount)
	}
}

// longCall holds a request open on a named pipe for several limits while
// sweeping, then lets it finish and requires that the session survived.
func (f *preStageFixture) longCall(t *testing.T, urlPath string, body any, pipe *os.File, content []byte) {
	t.Helper()
	f.router.silenceLimit = testSilenceLimit
	status := make(chan int, 1)
	go func() {
		code, _ := call(t, f.srv, urlPath, body)
		status <- code
	}()
	for range 6 {
		time.Sleep(testSilenceLimit / 2)
		f.router.endAbandonedSessions(context.Background())
	}
	if !f.hasSession(f.recvRun) {
		t.Errorf("the session was ended while %s was at work", urlPath)
	}
	if _, err := pipe.Write(content); err != nil {
		t.Fatal(err)
	}
	_ = pipe.Close()
	if code := <-status; code != http.StatusOK {
		t.Errorf("%s = %d, want 200", urlPath, code)
	}
	f.router.endAbandonedSessions(context.Background())
	if !f.hasSession(f.recvRun) {
		t.Errorf("the session was ended right after %s returned", urlPath)
	}
}

// TestLongVerifyKeepsTheSession pins that a call counts as alive however long
// it takes, and that the limit starts when it returns.
func TestLongVerifyKeepsTheSession(t *testing.T) {
	t.Parallel()
	f := newPreStageFixture(t)
	content := []byte("slow to read")
	sess := f.newSession()
	f.awaitContent(sess, "slow.bin", content)
	f.router.storeSession(sess)
	writeFiles(t, f.vol.Path, "slow.bin")
	pipe := pipeAt(t, filepath.Join(f.vol.Path, "slow.bin"))

	f.longCall(t, "/v1/sync/verify", syncproto.VerifyRequest{ReceiverRunID: f.recvRun}, pipe, content)
}

// TestLongPlanKeepsTheSession is the same for /plan, which moves files.
func TestLongPlanKeepsTheSession(t *testing.T) {
	t.Parallel()
	f := newPreStageFixture(t)
	old := []byte("the version before")
	f.seedIndexedFile(t, context.Background(), "doc.txt", old)
	sess := f.newSession()
	sess.dedupStrategy = syncproto.DedupStrategyCopy
	f.router.storeSession(sess)
	pipe := pipeAt(t, filepath.Join(f.vol.Path, "doc.txt"))

	f.longCall(t, "/v1/sync/plan", syncproto.PlanRequest{ReceiverRunID: f.recvRun, Entries: []syncproto.IndexEntry{
		{Path: "copy.txt", Blake3Hex: blakeHex(old), SizeBytes: int64(len(old)), MtimeNs: plannedMtimeNs},
	}}, pipe, old)
}

// forEachProtocol runs test against the agent over plain HTTP and over TLS,
// which speak different protocol versions with their own read deadlines.
func forEachProtocol(t *testing.T, test func(t *testing.T, f *preStageFixture, ts *httptest.Server)) {
	t.Helper()
	for _, secure := range []bool{false, true} {
		name := "http"
		if secure {
			name = "tls"
		}
		t.Run(name, func(t *testing.T) {
			f := newPreStageFixture(t)
			f.router.silenceLimit = testSilenceLimit
			ts := httptest.NewUnstartedServer(f.srv.Handler())
			if secure {
				ts.EnableHTTP2 = true
				ts.StartTLS()
			} else {
				ts.Start()
			}
			t.Cleanup(ts.Close)
			test(t, f, ts)
		})
	}
}

// slowUpload sends content over the network in pieces the test paces itself.
func slowUpload(t *testing.T, f *preStageFixture, ts *httptest.Server, content []byte, send func(io.Writer)) (int, error) {
	t.Helper()
	sess := f.newSession()
	f.awaitContent(sess, "a.bin", content)
	f.router.storeSession(sess)

	bodyReader, bodyWriter := io.Pipe()
	t.Cleanup(func() { _ = bodyWriter.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*testSilenceLimit)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL+syncproto.ContentPath(f.recvRun, blakeHex(content)), bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(content))
	req.Header.Set("Authorization", "Bearer test-token")
	go send(bodyWriter)
	resp, err := ts.Client().Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	if ts.TLS != nil && resp.ProtoMajor != 2 {
		t.Errorf("over TLS the sender speaks %s, want HTTP/2", resp.Proto)
	}
	return resp.StatusCode, nil
}

// TestTricklingUploadIsNotEnded pins that an upload that keeps receiving bytes
// is alive for as long as it takes.
func TestTricklingUploadIsNotEnded(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, f *preStageFixture, ts *httptest.Server) {
		content := []byte("twelve bytes")
		code, err := slowUpload(t, f, ts, content, func(w io.Writer) {
			for i := range content {
				time.Sleep(testSilenceLimit / 4)
				f.router.endAbandonedSessions(context.Background())
				if _, err := w.Write(content[i : i+1]); err != nil {
					return
				}
			}
			_ = w.(io.Closer).Close()
		})
		if err != nil || code != http.StatusOK {
			t.Fatalf("upload = (%d, %v), want 200", code, err)
		}
		if !f.hasSession(f.recvRun) {
			t.Fatal("the session was ended")
		}
	})
}

// TestStalledUploadIsBrokenOff pins that an upload that gets no bytes is given
// up after the limit, so the session can end.
func TestStalledUploadIsBrokenOff(t *testing.T) {
	t.Parallel()
	forEachProtocol(t, func(t *testing.T, f *preStageFixture, ts *httptest.Server) {
		content := []byte("first half|second half")
		started := time.Now()
		code, err := slowUpload(t, f, ts, content, func(w io.Writer) {
			_, _ = w.Write(content[:11])
		})
		if err != nil || code != http.StatusInternalServerError {
			t.Fatalf("upload = (%d, %v), want the receiver to give it up with a 500", code, err)
		}
		if waited := time.Since(started); waited < testSilenceLimit {
			t.Errorf("given up after %s, want at least %s", waited, testSilenceLimit)
		}
		if _, err := os.Lstat(filepath.Join(f.vol.Path, "a.bin")); !os.IsNotExist(err) {
			t.Errorf("a.bin exists (%v)", err)
		}
		time.Sleep(testSilenceLimit)
		f.router.endAbandonedSessions(context.Background())
		if f.hasSession(f.recvRun) {
			t.Fatal("the session outlived its upload by more than the limit")
		}
		if got := filesUnder(t, f.vol.Path); len(got) != 0 {
			t.Errorf("left in the folder: %q", got)
		}
	})
}

// TestRunsFailFreesTheFolder pins that a session whose run an operator failed
// is ended at once and leaves that run's record as the operator wrote it.
func TestRunsFailFreesTheFolder(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	runID := f.begin(t)
	f.plan(t, runID, "arrived.txt")
	if code, body := putContent(t, f.srv, runID, blakeHex([]byte("arrived.txt")), []byte("arrived.txt")); code != http.StatusOK {
		t.Fatalf("upload = %d (%s)", code, body)
	}
	if err := f.store.FinishRun(ctx, runID, store.RunStatusFailed, "marked failed manually", 0); err != nil {
		t.Fatal(err)
	}
	failed := f.run(t, runID)

	f.router.endAbandonedSessions(ctx)

	if f.hasSession(runID) {
		t.Fatal("the session of a failed run is still open")
	}
	f.requireFolderFree(t)
	if got := f.run(t, runID); got != failed {
		t.Errorf("run = %+v, want it unchanged: %+v", got, failed)
	}
	if _, err := os.Stat(filepath.Join(f.vol.Path, "arrived.txt")); err != nil {
		t.Errorf("the file that arrived: %v", err)
	}
}

// TestServingAgentEndsAbandonedSessions pins that the agent itself looks for
// abandoned sessions while it serves.
func TestServingAgentEndsAbandonedSessions(t *testing.T) {
	t.Parallel()
	f := newPreStageFixture(t)
	f.router.silenceLimit = testSilenceLimit
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- f.srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		<-served
	})
	runID := f.begin(t)
	for deadline := time.Now().Add(10 * testSilenceLimit); !f.router.acquireVolumeLock(f.volID); time.Sleep(testSilenceLimit / 4) {
		if time.Now().After(deadline) {
			t.Fatal("the agent never freed the folder")
		}
	}
	f.router.releaseVolumeLock(f.volID)
	if status := f.run(t, runID).Status; status == store.RunStatusRunning {
		t.Errorf("the folder is free and its run is %s", status)
	}
}
