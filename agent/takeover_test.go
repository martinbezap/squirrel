//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// tryBegin asks for a session as initiator and returns the run id of a 200.
func (f *preStageFixture) tryBegin(t *testing.T, initiator string) (code int, runID int64) {
	t.Helper()
	code, body := call(t, f.srv, "/v1/sync/begin", syncproto.BeginRequest{
		Volume: f.vol.Name, InitiatorNodeName: initiator, InitiatorRunID: 101,
		ProtocolVersion: syncproto.ProtocolVersionInlineTransfer,
	})
	var resp syncproto.BeginResponse
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Error(err)
		}
	}
	return code, resp.ReceiverRunID
}

func (f *preStageFixture) openSessions() (ids []int64) {
	f.router.mu.Lock()
	defer f.router.mu.Unlock()
	for id := range f.router.sessions {
		ids = append(ids, id)
	}
	return ids
}

func (f *preStageFixture) closeFailed(t *testing.T, runID int64) {
	t.Helper()
	req := syncproto.CloseRequest{ReceiverRunID: runID, Status: store.RunStatusFailed}
	if code, body := call(t, f.srv, "/v1/sync/close", req); code != http.StatusOK {
		t.Fatalf("close = %d (%s)", code, body)
	}
}

// TestSenderStartsOver pins that a sender whose session is left open gets a new
// one at once, and that the old one ends as a failed run which keeps what
// arrived and takes no more calls.
func TestSenderStartsOver(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	old := f.begin(t)
	f.plan(t, old, "arrived.txt", "late.txt")
	if code, body := putContent(t, f.srv, old, blakeHex([]byte("arrived.txt")), []byte("arrived.txt")); code != http.StatusOK {
		t.Fatalf("upload = %d (%s)", code, body)
	}

	code, next := f.tryBegin(t, "peerA")
	if code != http.StatusOK {
		t.Fatalf("begin over the left session = %d, want 200", code)
	}

	run := f.run(t, old)
	if run.Status != store.RunStatusFailed || !strings.Contains(run.Error.String, "peerA started a new sync") {
		t.Errorf("old run = %q (%q), want failed with the reason", run.Status, run.Error.String)
	}
	if _, err := f.store.GetByPath(ctx, f.volID, "arrived.txt"); err != nil {
		t.Errorf("arrived.txt has no row: %v", err)
	}
	if code, reply := putContent(t, f.srv, old, blakeHex([]byte("late.txt")), []byte("late.txt")); code != http.StatusNotFound {
		t.Errorf("late upload = %d (%s), want 404", code, reply)
	}
	req := syncproto.CloseRequest{ReceiverRunID: old, Status: store.RunStatusSuccess}
	if code, reply := call(t, f.srv, "/v1/sync/close", req); code != http.StatusNotFound {
		t.Errorf("late close = %d (%s), want 404", code, reply)
	}
	if _, err := os.Lstat(filepath.Join(f.vol.Path, "late.txt")); !os.IsNotExist(err) {
		t.Errorf("late.txt exists (%v)", err)
	}
	f.plan(t, next, "late.txt")
	if code, body := putContent(t, f.srv, next, blakeHex([]byte("late.txt")), []byte("late.txt")); code != http.StatusOK {
		t.Fatalf("upload of the new session = %d (%s)", code, body)
	}
	f.closeFailed(t, next)
	f.requireFolderFree(t)
}

// TestBeginLeavesABusyFolderAlone pins what a new session never takes over:
// another sender's session, one with a call at work, and the lock of an index or
// audit.
func TestBeginLeavesABusyFolderAlone(t *testing.T) {
	refused := func(t *testing.T, f *preStageFixture, initiator string) {
		t.Helper()
		if code, _ := f.tryBegin(t, initiator); code != http.StatusConflict {
			t.Errorf("begin as %s = %d, want 409", initiator, code)
		}
	}
	t.Run("another sender", func(t *testing.T) {
		f := newPreStageFixture(t)
		old := f.begin(t)
		refused(t, f, "peerB")
		if !f.hasSession(old) || f.run(t, old).Status != store.RunStatusRunning {
			t.Error("the session of peerA was ended")
		}
	})
	t.Run("a call at work", func(t *testing.T) {
		f := newPreStageFixture(t)
		old := f.begin(t)
		content := []byte("first half|second half")
		f.router.mu.Lock()
		f.awaitContent(f.router.sessions[old], "a.bin", content)
		f.router.mu.Unlock()
		body, status := startUpload(t, f.srv, old, content)
		if _, err := body.Write(content[:11]); err != nil {
			t.Fatal(err)
		}
		waitForPart(t, f.vol.Path, content[:11])

		refused(t, f, "peerA")

		if _, err := body.Write(content[11:]); err != nil {
			t.Fatal(err)
		}
		_ = body.Close()
		if code := <-status; code != http.StatusOK {
			t.Errorf("upload = %d, want 200", code)
		}
	})
	t.Run("an index or audit", func(t *testing.T) {
		f := newPreStageFixture(t)
		if !f.router.acquireVolumeLock(f.volID) {
			t.Fatal("lock")
		}
		refused(t, f, "peerA")
	})
}

// TestConcurrentBeginsLeaveOneSession pins that new sessions asked for at once
// end the left one once and leave exactly one in charge of the folder.
func TestConcurrentBeginsLeaveOneSession(t *testing.T) {
	f := newPreStageFixture(t)
	left := f.begin(t)

	const senders = 8
	codes := make([]int, senders)
	runs := make([]int64, senders)
	var wg sync.WaitGroup
	for i := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], runs[i] = f.tryBegin(t, "peerA")
		}()
	}
	wg.Wait()

	open := f.openSessions()
	if len(open) != 1 || open[0] == left {
		t.Fatalf("open sessions = %v, want one new one (replies %v)", open, codes)
	}
	for i, code := range codes {
		switch {
		case code == http.StatusOK && runs[i] != open[0]:
			if got := f.run(t, runs[i]).Status; got != store.RunStatusFailed {
				t.Errorf("run %d = %q, want failed once taken over", runs[i], got)
			}
		case code != http.StatusOK && code != http.StatusConflict:
			t.Errorf("begin = %d, want 200 or 409", code)
		}
	}
	if f.router.acquireVolumeLock(f.volID) {
		t.Fatal("the folder is unlocked beside an open session")
	}
	f.closeFailed(t, open[0])
	f.requireFolderFree(t)
}

// TestLateCallRacingANewSession pins that an upload of the left session either
// arrives before a new one takes over, keeping the folder, or writes nothing.
func TestLateCallRacingANewSession(t *testing.T) {
	f := newPreStageFixture(t)
	for round := range 40 {
		path := fmt.Sprintf("race-%d.txt", round)
		landed := filepath.Join(f.vol.Path, path)
		old := f.begin(t)
		f.plan(t, old, path)
		var upload, begun int
		var next int64
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			upload, _ = putContent(t, f.srv, old, blakeHex([]byte(path)), []byte(path))
		}()
		go func() {
			defer wg.Done()
			begun, next = f.tryBegin(t, "peerA")
		}()
		wg.Wait()

		_, err := os.Lstat(landed)
		switch {
		case upload == http.StatusOK && err == nil:
		case upload == http.StatusNotFound && os.IsNotExist(err) && begun == http.StatusOK:
		default:
			t.Fatalf("upload = %d, begin = %d, file: %v", upload, begun, err)
		}
		if begun == http.StatusOK {
			f.closeFailed(t, next)
		} else {
			f.closeFailed(t, old)
		}
		f.requireFolderFree(t)
	}
}
