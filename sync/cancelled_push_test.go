package sync

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// testStallTimeout ends a test's hung call. It bounds the push's other calls
// too, and on a busy machine an ordinary one can take well over 50ms.
const testStallTimeout = 2 * time.Second

// cancelAt cancels the push at its first call named at that comes after the run
// began, and holds that call while held is open.
type cancelAt struct {
	transport
	at     string
	began  *bool
	cancel context.CancelFunc
	held   chan struct{}
}

func (c cancelAt) reach(at string) {
	if *c.began && at == c.at {
		c.cancel()
		if c.held != nil {
			<-c.held
		}
	}
}

func (c cancelAt) Put(ctx context.Context, name string, r io.Reader, mtime time.Time) error {
	c.reach("put")
	return c.transport.Put(ctx, name, r, mtime)
}

func (c cancelAt) Rename(ctx context.Context, from, to string) error {
	c.reach("rename")
	return c.transport.Rename(ctx, from, to)
}

func (c cancelAt) Flush(ctx context.Context, dirs ...string) error {
	c.reach("flush")
	return c.transport.Flush(ctx, dirs...)
}

// cancelledPush pushes through h, cancelling it as through says.
func cancelledPush(t *testing.T, h Handler, root *destinationRoot, opts Options, through cancelAt) (Report, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	began := false
	through.began, through.cancel = &began, cancel
	open := root.openTransport
	root.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
		raw, err := open(ctx, d)
		through.transport = raw
		return through, err
	}
	opts.OnRunID = func(int64) { began = true }
	return h.Push(ctx, opts)
}

func wantRunStatus(t *testing.T, s *store.Store, runID int64, status string) {
	t.Helper()
	run, err := s.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun(%d): %v", runID, err)
	}
	if run.Status != status || run.EndedAtNs.Valid == (status == store.RunStatusRunning) {
		t.Errorf("run %d = %q, ended %t; want %q", runID, run.Status, run.EndedAtNs.Valid, status)
	}
}

func wantAborted(t *testing.T, s *store.Store, rep Report, err error) {
	t.Helper()
	if err == nil || rep.Status != store.RunStatusAborted || rep.FinishErr != nil {
		t.Fatalf("cancelled push: status=%q err=%v finish=%v", rep.Status, err, rep.FinishErr)
	}
	wantRunStatus(t, s, rep.RunID, store.RunStatusAborted)
}

func TestCancelledMirrorPushEndsAborted(t *testing.T) {
	for _, at := range []string{"put", "flush", "rename"} {
		t.Run(at, func(t *testing.T) {
			f := setupMirrorFixture(t)
			f.write(t, "a.txt", "alpha")
			f.write(t, "b.txt", "beta")
			f.index(t)
			h := f.handler(t)

			rep, err := cancelledPush(t, h, h.destinationRoot, Options{}, cancelAt{at: at})

			wantAborted(t, f.store, rep, err)
			f.mustPush(t)
		})
	}
}

func TestCancelledPackedPushEndsAborted(t *testing.T) {
	v := setupTwoVolumes(t, config.LayoutPacked)
	h, err := HandlerFor(v.store, nil, Pair{Volume: v.vols["pics"], Destination: v.dest})
	if err != nil {
		t.Fatalf("HandlerFor: %v", err)
	}

	rep, err := cancelledPush(t, h, h.(*packedHandler).art.destinationRoot, Options{Init: true}, cancelAt{at: "put"})

	if rep.RunID == 0 {
		t.Fatalf("the push was cancelled before its run: %v", err)
	}
	wantAborted(t, v.store, rep, err)
	v.mustPush(t, "pics")
}

func TestCancelledKopiaPushEndsAborted(t *testing.T) {
	shim := filepath.Dir(installFakeKopia(t))
	if err := os.Rename(filepath.Join(shim, "kopia"), filepath.Join(shim, "kopia.real")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shim, "kopia"), []byte(`#!/bin/sh
if [ "$1 $2" = "snapshot create" ] && [ -n "$KOPIA_FAKE_HANG" ]; then
  : > "$KOPIA_FAKE_HANG"
  exec sleep 60
fi
exec "$(dirname "$0")/kopia.real" "$@"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv("KOPIA_FAKE_HANG", started)
	f := setupKopiaFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	rep, err := RunPair(ctx, f.store, f.tools, f.pair, Options{})

	wantAborted(t, f.store, rep, err)
	t.Setenv("KOPIA_FAKE_HANG", "")
	if rep, err := RunPair(context.Background(), f.store, f.tools, f.pair, Options{}); err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("next push: status=%q err=%v", rep.Status, err)
	}
}

func TestCancelledNodePushEndsAborted(t *testing.T) {
	f := setupNodeFixture(t)
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(f.initVol.Path, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.indexInitiator(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	receiver := f.server.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut {
			cancel()
		}
		receiver.ServeHTTP(w, req)
	}))
	t.Cleanup(front.Close)
	endpoint, err := url.Parse(front.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.node.Endpoint = endpoint

	rep, err := SyncNode(ctx, f.initStore, f.initVol, f.node, Options{})

	wantAborted(t, f.initStore, rep, err)
	if rep, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{}); err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("next push: status=%q err=%v", rep.Status, err)
	}
}

// A push that was cancelled ends once the call it is in has returned.
func TestCancelledPushStaysRunningWhileACallHangs(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	h := f.handler(t)
	held, runs := make(chan struct{}), make(chan int64, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	open := h.openTransport
	began := false
	h.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
		raw, err := open(ctx, d)
		return cancelAt{transport: raw, at: "put", began: &began, cancel: cancel, held: held}, err
	}
	done := make(chan Report, 1)
	go func() {
		rep, _ := h.Push(ctx, Options{OnRunID: func(id int64) { began = true; runs <- id }})
		done <- rep
	}()
	runID := <-runs
	<-ctx.Done()
	select {
	case rep := <-done:
		t.Fatalf("push returned %q while its call hangs", rep.Status)
	case <-time.After(100 * time.Millisecond):
	}
	wantRunStatus(t, f.store, runID, store.RunStatusRunning)

	close(held)
	<-done
	wantRunStatus(t, f.store, runID, store.RunStatusAborted)
}

// A call the push gave up on can still write, so a push cancelled meanwhile
// stays running.
func TestCancelledPushStaysRunningWhileAGivenUpCallCanStillWrite(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	h := f.handler(t)
	h.stallTimeout = testStallTimeout
	held := make(chan struct{})
	t.Cleanup(func() {
		close(held)
		for stalledCounter("usb").Load() > 0 {
			time.Sleep(time.Millisecond)
		}
	})

	rep, err := cancelledPush(t, h, h.destinationRoot, Options{}, cancelAt{at: "put", held: held})

	if err == nil || stalledCounter("usb").Load() == 0 {
		t.Fatalf("push = %v with %d pending calls, want it to give up on one", err, stalledCounter("usb").Load())
	}
	wantRunStatus(t, f.store, rep.RunID, store.RunStatusRunning)
}
