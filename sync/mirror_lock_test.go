package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/store/storetest"
)

// TestMirrorPushKeepsItsTreeWhileItsRunIsEnded: a run ended from outside says
// nothing about its process. While that process works, a verify pass takes no
// lost copy back and a second push of the volume is refused.
func TestMirrorPushKeepsItsTreeWhileItsRunIsEnded(t *testing.T) {
	ctx := context.Background()
	f := setupMirrorFixture(t)
	f.pair.Destination.Concurrency = 1
	f.write(t, "a.txt", "first")
	f.write(t, "sub/b.txt", "second")
	f.index(t)
	f.mustPush(t)
	putA, putB := f.setAside(t, f.dest("a.txt")), f.setAside(t, f.dest("sub/b.txt"))
	f.verify(t)
	putA()
	putB()

	var abortErr, verifyErr, secondErr, dryErr error
	var meanwhile RemoteVerifyReport
	var second Report
	rep, err := f.pushVia(t, Options{}, func(tr transport) transport {
		return statHook{transport: tr, name: "pics/a.txt", once: &gosync.Once{}, hook: func() {
			abortErr = storetest.EndRunningRuns(ctx, f.store)
			meanwhile, verifyErr = VerifyRemote(ctx, f.store, f.pair.Destination)
			second, secondErr = f.push(t, Options{})
			_, dryErr = f.push(t, Options{DryRun: true})
		}}
	})

	if abortErr != nil || verifyErr != nil || meanwhile.PathsBack != 0 || !meanwhile.Clean() {
		t.Errorf("abort = %v; verify = %+v, %v; want nothing taken back and no finding", abortErr, meanwhile, verifyErr)
	}
	if !errors.Is(secondErr, ErrRefused) || !strings.Contains(secondErr.Error(), "another squirrel process still works in the folder \"pics\" on destination \"usb\"") ||
		!strings.Contains(secondErr.Error(), "restart the agent") || second.Status != store.RunStatusRefused {
		t.Errorf("second push: status=%q err=%v; want it refused while the first one works", second.Status, secondErr)
	}
	if dryErr != nil {
		t.Errorf("dry run = %v, want one that takes no lock", dryErr)
	}
	if err != nil || rep.Status != store.RunStatusSuccess || rep.Transfer.Errors != 0 {
		t.Errorf("first push: status=%q errors=%d warnings=%v err=%v", rep.Status, rep.Transfer.Errors, rep.Warnings, err)
	}
	f.checkRecordsVouch(t)
}

// TestMirrorPushThatLostItsRunBeforeItStartedIsRefused: another push and an
// offload may have run since, so a push whose run was ended before it had the
// volume's tree does nothing.
func TestMirrorPushThatLostItsRunBeforeItStartedIsRefused(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.index(t)
	f.mustPush(t)
	f.write(t, "a.txt", "second")
	f.index(t)

	var meanwhile gosync.Once
	rep, err := f.push(t, Options{OnRunID: func(int64) {
		meanwhile.Do(func() {
			if err := storetest.EndRunningRuns(context.Background(), f.store); err != nil {
				t.Fatal(err)
			}
			f.mustPush(t)
			f.offload(t, "a.txt")
		})
	}})
	if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused || rep.Transfer.Transferred != 0 {
		t.Fatalf("push: status=%q transferred=%d err=%v; want it refused", rep.Status, rep.Transfer.Transferred, err)
	}
	f.checkRecordsVouch(t)
}

// TestMirrorPushLeavesNoLockBehind: a push that ends in a failure frees the
// volume's tree as a successful one does.
func TestMirrorPushLeavesNoLockBehind(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.index(t)
	if rep, err := f.pushCrashing(t, func(c transportCall) bool { return c.op == "rename" }, crashBefore); err == nil && rep.Status == store.RunStatusSuccess {
		t.Fatalf("push = %+v, want it to fail", rep)
	}
	lock, err := f.store.LockSync("pics", "usb")
	if err != nil {
		t.Fatalf("LockSync after a failed push = %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestMirrorPushWaitsOutShortHolds: a verify pass holds the volume's tree for
// one copy at a time, however many in a row, and a push gets it between two.
func TestMirrorPushWaitsOutShortHolds(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.index(t)

	held, stop, done := make(chan struct{}), make(chan struct{}), make(chan error)
	go func() {
		var once gosync.Once
		for {
			lock, err := f.store.LockSync("pics", "usb")
			switch {
			case errors.Is(err, store.ErrSyncLocked):
			case err != nil:
				done <- err
				return
			default:
				once.Do(func() { close(held) })
				time.Sleep(2 * time.Millisecond)
				_ = lock.Close()
			}
			select {
			case <-stop:
				done <- nil
				return
			case <-time.After(200 * time.Microsecond):
			}
		}
	}()
	<-held
	f.mustPush(t)
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestMirrorPushEndsItsWaitWhenCancelled: a cancelled push leaves a held tree
// at once.
func TestMirrorPushEndsItsWaitWhenCancelled(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.index(t)
	lock, err := f.store.LockSync("pics", "usb")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now()
	_, err = RunPair(ctx, f.store, f.pair, Options{OnRunID: func(int64) {
		time.AfterFunc(50*time.Millisecond, cancel)
	}})

	if !errors.Is(err, context.Canceled) || time.Since(started) > 2*time.Second {
		t.Fatalf("push = %v after %v, want it cancelled at once", err, time.Since(started))
	}
}

// hungRename holds the rename of from until release is closed, as a call that is
// already inside the kernel does: it lands on the disk whatever the push has
// closed meanwhile. landed carries its result.
type hungRename struct {
	transport
	root, from string
	release    chan struct{}
	landed     chan error
}

func (h hungRename) Rename(ctx context.Context, from, to string) error {
	if from != h.from {
		return h.transport.Rename(ctx, from, to)
	}
	target := filepath.Join(h.root, filepath.FromSlash(to))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	<-h.release
	err := os.Rename(filepath.Join(h.root, filepath.FromSlash(from)), target)
	h.landed <- err
	return err
}

// TestMirrorKeepsItsTreeWhileAGivenUpRenameCanStillLand: a push gives up on the
// rename that moves a version into the history. Another process has no count of
// that call, and may not sync the folder until it has returned, or the late
// rename moves the version that process wrote there without a record.
func TestMirrorKeepsItsTreeWhileAGivenUpRenameCanStillLand(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	f.write(t, "a.txt", "alpha two")
	f.index(t)
	release, landed := make(chan struct{}), make(chan error, 1)
	h := f.handler(t)
	h.stallTimeout = testStallTimeout
	h.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
		raw, err := openDestinationTransport(ctx, d)
		return hungRename{transport: raw, root: f.dst, from: "pics/a.txt", release: release, landed: landed}, err
	}
	if _, err := h.Push(context.Background(), Options{}); err == nil || stalledCounter("usb").Load() != 1 {
		t.Fatalf("push over a hung rename = %v, want it to give up on one call", err)
	}

	stalledCalls.Delete("usb")
	if _, err := f.push(t, Options{}); err == nil || !strings.Contains(err.Error(), "still works in the folder") {
		t.Errorf("push of another process while the rename is pending = %v, want a refusal", err)
	}
	close(release)
	if err := <-landed; err != nil {
		t.Fatalf("the given-up rename: %v", err)
	}
	f.mustPush(t)
	if got := f.readDest(t, "a.txt"); got != "alpha two" {
		t.Errorf("a.txt on the mirror = %q, want the new version", got)
	}
	f.checkInvariants(t, nil)
}
