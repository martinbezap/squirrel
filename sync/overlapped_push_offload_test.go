package sync

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// serveHeldAtClose serves like serveNode, and holds every sync at its close:
// it is uploaded and verified, and its rows are yet to be committed. Each close
// sends on held and waits for a receive on release.
func serveHeldAtClose(t *testing.T, name string, s *store.Store, cfg *config.Config) (node *config.Node, held, release chan struct{}) {
	t.Helper()
	srv, err := agent.New(agent.Config{
		Listen: "127.0.0.1:0", Token: "test-token", Version: "test", Live: config.NewLive(cfg),
	}, s)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	held, release = make(chan struct{}), make(chan struct{})
	stop := make(chan struct{})
	handler := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/sync/close") {
			select {
			case held <- struct{}{}:
			case <-stop:
			}
			select {
			case <-release:
			case <-stop:
			}
		}
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(func() { close(stop) })
	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &config.Node{Name: name, Endpoint: endpoint, Token: "test-token"}, held, release
}

// overlap is a peerWord whose nas sends to the laptop while the laptop pushes
// to the target it requires.
type overlap struct {
	*peerWord
	lapNode       *config.Node
	held, release chan struct{}
	sent          chan error
	// push is the laptop's push to the target.
	push func(t *testing.T)
}

// setupOverlap has the laptop push once to the target while it holds late.jpg's
// successor and nothing of late.jpg, which nas deleted before its first sync.
// late.jpg then returns on nas, so the push covers its origin run.
func setupOverlap(t *testing.T, require string, push func(t *testing.T, o *overlap)) *overlap {
	t.Helper()
	o := &overlap{peerWord: setupPeerWord(t), sent: make(chan error, 1)}
	o.lapVol.OffloadRequires = []string{require}
	o.lapVol.SyncTo = []string{require}
	o.lapNode, o.held, o.release = serveHeldAtClose(t, "lap", o.lap, &config.Config{
		Volumes: map[string]*config.Volume{"pics": o.lapVol},
	})
	o.push = func(t *testing.T) { push(t, o) }

	o.nasWrites(t, "late.jpg", "late photo")
	removeAndIndex(t, o.nas, o.nasVol, "late.jpg")
	o.nasWrites(t, "first.jpg", "first photo")
	o.startSend(t)
	o.finishSend(t)
	indexPics(t, o.lap, o.lapVol)
	return o
}

func (o *overlap) nasWrites(t *testing.T, rel, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(o.nasVol.Path, rel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPics(t, o.nas, o.nasVol)
}

// startSend starts a sync from nas to the laptop and returns once it is held at
// its close.
func (o *overlap) startSend(t *testing.T) {
	t.Helper()
	go func() {
		rep, err := SyncNode(context.Background(), o.nas, o.nasVol, o.lapNode, Options{})
		if err == nil && rep.Status != store.RunStatusSuccess {
			err = fmt.Errorf("status %q, warnings %v", rep.Status, rep.Warnings)
		}
		o.sent <- err
	}()
	select {
	case <-o.held:
	case err := <-o.sent:
		t.Fatalf("sync nas to lap ended before its close: %v", err)
	}
}

func (o *overlap) finishSend(t *testing.T) {
	t.Helper()
	o.release <- struct{}{}
	if err := <-o.sent; err != nil {
		t.Fatalf("sync nas to lap: %v", err)
	}
}

// arriveDuringPush has late.jpg reach the laptop from nas while the laptop
// pushes.
func (o *overlap) arriveDuringPush(t *testing.T) {
	t.Helper()
	o.nasWrites(t, "late.jpg", "late photo")
	o.startSend(t)
	o.push(t)
	o.finishSend(t)
}

// requireFreedAfterNextPush requires first.jpg, which one push covered, to be
// freed, and late.jpg to stay, refused as not pushed, until the next push frees
// it.
func (o *overlap) requireFreedAfterNextPush(t *testing.T) {
	t.Helper()
	o.requireFreed(t, "first.jpg")
	if f := o.requireKept(t, "late.jpg"); f.Kind != offload.FailureNotPushed {
		t.Fatalf("late.jpg refused as %+v, want %s", f, offload.FailureNotPushed)
	}
	o.push(t)
	o.requireFreed(t, "late.jpg")
}

func (o *overlap) requireFreed(t *testing.T, rel string) {
	t.Helper()
	if res := o.offload(t, rel); res.Outcome != offload.OutcomeOffloaded {
		t.Fatalf("offload %s = %+v, want it offloaded", rel, res)
	}
}

// overlapToDisk has the laptop push to offsite, a destination of its own with
// the given layout.
func overlapToDisk(t *testing.T, layout string) *overlap {
	t.Helper()
	root := filepath.Join(t.TempDir(), "offsite")
	o := setupOverlap(t, "offsite", func(t *testing.T, o *overlap) {
		rep, err := RunPair(context.Background(), o.lap, Pair{Volume: o.lapVol, Destination: o.offsite}, Options{Init: true})
		if err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push to offsite: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
		}
	})
	_, o.offsite = loadOffsiteAs(t, o.lapVol.Path, root, layout)
	return o
}

const (
	mirrorLayout = "format = \"mirror\"\n"
	packedLayout = "format = \"encrypted\"\n"
)

// requireInManifest requires a segment of the volume to name rel as present.
func requireInManifest(t *testing.T, dest *config.Destination, rel string) {
	t.Helper()
	dir, volume := ManifestDirName, testNames().volumeDir("pics")
	if dest.Format == config.FormatMirror {
		dir, volume = IndexDirName, "pics"
	}
	segments, err := filepath.Glob(filepath.Join(dest.Root, volume, dir, "run-*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, segment := range segments {
		var entries []ManifestEntry
		if dest.Format == config.FormatMirror {
			entries = readJSONLines[ManifestEntry](t, segment)
		} else {
			entries = parseJSONLines[ManifestEntry](t, decryptedWithTestKey(t, segment))
		}
		for _, entry := range entries {
			if entry.Path == rel && entry.Status == store.StatusPresent {
				return
			}
		}
	}
	t.Fatalf("no manifest segment of %d names %s", len(segments), rel)
}

func overlapToNode(t *testing.T) (*overlap, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "nas2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	second := openStoreWithName(t, filepath.Join(root, "nas2.db"), "nas2")
	node := serveNode(t, "nas2", second, &config.Config{
		Volumes: map[string]*config.Volume{"pics": {Name: "pics", Path: dir, Mode: mutable}},
	})
	o := setupOverlap(t, "nas2", func(t *testing.T, o *overlap) {
		rep, err := SyncNode(context.Background(), o.lap, o.lapVol, node, Options{})
		if err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push to nas2: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
		}
	})
	o.machines["nas2"] = holdsAll
	o.push(t)
	return o, dir
}

func TestOffloadKeepsFileThatArrivedDuringANodePush(t *testing.T) {
	o, nas2Dir := overlapToNode(t)
	o.arriveDuringPush(t)

	o.requireFreedAfterNextPush(t)
	if got, err := os.ReadFile(filepath.Join(nas2Dir, "late.jpg")); err != nil || string(got) != "late photo" {
		t.Fatalf("nas2 holds %q, %v; want the late photo", got, err)
	}
}

func TestOffloadKeepsFileThatArrivedDuringAMirrorPush(t *testing.T) {
	o := overlapToDisk(t, mirrorLayout)
	o.push(t)
	o.arriveDuringPush(t)

	o.requireFreedAfterNextPush(t)
	if got, err := os.ReadFile(filepath.Join(o.offsite.Root, "pics", "late.jpg")); err != nil || string(got) != "late photo" {
		t.Fatalf("the mirror holds %q, %v; want the late photo", got, err)
	}
}

func TestOffloadKeepsFileThatArrivedDuringAPackedPush(t *testing.T) {
	o := overlapToDisk(t, packedLayout)
	o.push(t)
	o.arriveDuringPush(t)

	o.requireFreedAfterNextPush(t)
	requireInManifest(t, o.offsite, "late.jpg")
	if _, err := os.Stat(objectIn(o.offsite, "late photo")); err != nil {
		t.Fatalf("offsite object of the late photo: %v", err)
	}
}

// TestOffloadKeepsAPathWhoseContentTheTargetHoldsElsewhere: the target has the
// content under another path, so the record of that copy proves the bytes, and
// only the next push brings the path.
func TestOffloadKeepsAPathWhoseContentTheTargetHoldsElsewhere(t *testing.T) {
	for name, layout := range map[string]string{"mirror": mirrorLayout, "packed": packedLayout} {
		t.Run(name, func(t *testing.T) {
			o := overlapToDisk(t, layout)
			o.lapWrites(t, "copy.jpg", "late photo")
			o.push(t)
			o.arriveDuringPush(t)

			o.requireFreedAfterNextPush(t)
			requireInManifest(t, o.offsite, "late.jpg")
		})
	}
}

// TestOffloadFreesFileOfAFailedRunOnceTheTargetHoldsIt: `squirrel runs fail`
// ends the receiving run while its session is alive. What arrived is listed by
// then, so the laptop's next push takes it to the target.
func TestOffloadFreesFileOfAFailedRunOnceTheTargetHoldsIt(t *testing.T) {
	o, nas2Dir := overlapToNode(t)
	o.nasWrites(t, "late.jpg", "late photo")
	o.startSend(t)
	o.failReceivingRun(t)
	o.push(t)
	o.release <- struct{}{}

	if err := <-o.sent; err == nil {
		t.Error("the close of a failed run succeeded")
	}
	if got, err := os.ReadFile(filepath.Join(nas2Dir, "late.jpg")); err != nil || string(got) != "late photo" {
		t.Fatalf("nas2 holds %q, %v; want the late photo", got, err)
	}
	o.requireFreed(t, "first.jpg")
	o.requireFreed(t, "late.jpg")
}

// failReceivingRun does to the laptop's one running run what `squirrel runs
// fail` does.
func (o *overlap) failReceivingRun(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	runs, err := o.lap.ListRuns(ctx, store.ListRunsOpts{Descending: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.Status == store.RunStatusRunning {
			if err := o.lap.FinishRun(ctx, r.ID, store.RunStatusFailed, "marked failed manually", 0); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("no running run on the laptop")
}
