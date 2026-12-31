package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/store/storetest"
)

// losingNas is nas behind a connection that stops in the upload of one content,
// after everything before it has arrived. It loses that upload once.
type losingNas struct {
	held, release chan struct{}
	lost, stopped atomic.Bool
}

func (p *peerWord) loseNasAt(t *testing.T, body string) *losingNas {
	t.Helper()
	srv, err := agent.New(agent.Config{
		Listen: "127.0.0.1:0", Token: "test-token", Version: "test",
		Live: config.NewLive(&config.Config{
			Volumes:      map[string]*config.Volume{"pics": p.nasVol},
			Destinations: map[string]*config.Destination{"offsite": p.offsite},
		}),
	}, p.nas)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	l := &losingNas{held: make(chan struct{}), release: make(chan struct{})}
	handler := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, blake3Hex(body)) && l.stopped.CompareAndSwap(false, true) {
			close(l.held)
			<-l.release
			l.lost.Store(true)
		}
		if l.lost.Load() {
			http.Error(w, "connection lost", http.StatusBadGateway)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(ts.Close)
	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.nasNode = &config.Node{Name: "nas", Endpoint: endpoint, Token: "test-token"}
	return l
}

// requireNotAtOffsite has nas push and the laptop pull, and requires the laptop
// to count this many of its files as not at offsite.
func (p *peerWord) requireNotAtOffsite(t *testing.T, when string, want int) {
	t.Helper()
	ctx := context.Background()
	rep, err := RunPair(ctx, p.nas, Pair{Volume: p.nasVol, Destination: p.offsite}, Options{Init: true})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("%s: push to offsite: status=%q err=%v", when, rep.Status, err)
	}
	p.lapPulls(t)
	report, err := status.Build(ctx, p.lap, &config.Config{Volumes: map[string]*config.Volume{"pics": p.lapVol}})
	if err != nil {
		t.Fatal(err)
	}
	for _, place := range report.Volumes[0].Fleet {
		if place.Name == "offsite" {
			if !place.MissingKnown || place.Missing != want {
				t.Errorf("%s: offsite misses %d files (known %v), want %d", when, place.Missing, place.MissingKnown, want)
			}
			return
		}
	}
	t.Fatalf("%s: status has no row for offsite: %+v", when, report.Volumes[0].Fleet)
}

// lapHas writes a file on the laptop, for a later index run to find.
func (p *peerWord) lapHas(t *testing.T, rel, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.lapVol.Path, rel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (p *peerWord) endReceivedRun(t *testing.T, end func(runID int64) error) {
	t.Helper()
	runs, err := p.nas.ListRuns(context.Background(), store.ListRunsOpts{Descending: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.PeerNodeID.Valid && r.Status == store.RunStatusRunning {
			if err := end(r.ID); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("no running received sync on nas")
}

// TestAPushClaimsNothingOfAReceivedSyncThatHasNotFinished: a small file of the
// laptop has arrived on nas and a big one of the same index run has not. However
// that sync ends, what nas sends on covers neither until a later one finishes.
func TestAPushClaimsNothingOfAReceivedSyncThatHasNotFinished(t *testing.T) {
	ctx := context.Background()
	ends := map[string]func(*peerWord, int64) error{
		"failed by hand": func(p *peerWord, id int64) error {
			return p.nas.FinishRun(ctx, id, store.RunStatusFailed, "marked failed manually", 0)
		},
		"aborted at agent start": func(p *peerWord, _ int64) error {
			return storetest.EndRunningRuns(ctx, p.nas)
		},
		"ended by the next sync": nil,
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			p := setupPeerWord(t)
			nas := p.loseNasAt(t, "a big film")
			p.lapAdds(t, "old.txt", "old photo")
			indexPics(t, p.nas, p.nasVol)
			p.requireNotAtOffsite(t, "before", 0)
			p.lapHas(t, "small.txt", "little note")
			p.lapHas(t, "big.bin", "a big film")
			indexPics(t, p.lap, p.lapVol)

			sent := make(chan error, 1)
			go func() {
				_, err := SyncNode(ctx, p.lap, p.lapVol, p.nasNode, Options{})
				sent <- err
			}()
			<-nas.held
			p.requireNotAtOffsite(t, "while the sync runs", 2)
			close(nas.release)
			if err := <-sent; err == nil {
				t.Fatal("the sync went through a lost connection")
			}
			nas.lost.Store(false)

			p.lapVol.SyncTo = append(p.lapVol.SyncTo, "offsite")
			res := p.offload(t, "big.bin")
			if res.Outcome != offload.OutcomeNotDurable || len(res.Failures) != 1 || res.Failures[0].Kind != offload.FailureNotPushed {
				t.Errorf("offload big.bin = %+v, want it refused: this machine never pushed to offsite", res)
			}
			p.lapVol.SyncTo = []string{"nas"}

			if end != nil {
				p.endReceivedRun(t, func(id int64) error { return end(p, id) })
				p.requireNotAtOffsite(t, "after the run ended", 2)
			}
			p.lapAdds(t, "next.txt", "next photo")
			p.requireNotAtOffsite(t, "after a sync that finished", 0)
		})
	}
}

// blockDocs puts a symlink to nothing where nas needs the folder docs.
func (p *peerWord) blockDocs(t *testing.T) {
	t.Helper()
	if err := os.Symlink("nowhere", filepath.Join(p.nasVol.Path, "docs")); err != nil {
		t.Fatal(err)
	}
}

// lapSendsBlocked indexes the laptop and syncs while docs/film can't be
// written on nas.
func (p *peerWord) lapSendsBlocked(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(p.lapVol.Path, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	p.lapWrites(t, "docs/film", "a short film")
	rep, err := SyncNode(context.Background(), p.lap, p.lapVol, p.nasNode, Options{})
	if err != nil || rep.Status != store.RunStatusPartial {
		t.Fatalf("sync past a blocked path: status=%q err=%v", rep.Status, err)
	}
}

// setupDropped has old.txt on nas, on the laptop and at offsite, and then a
// sync which delivers small.txt and loses the connection before big.bin.
func setupDropped(t *testing.T) *peerWord {
	t.Helper()
	p := setupPeerWord(t)
	nas := p.loseNasAt(t, "a big film")
	p.lapAdds(t, "old.txt", "old photo")
	indexPics(t, p.nas, p.nasVol)
	p.requireNotAtOffsite(t, "before", 0)
	p.lapHas(t, "small.txt", "little note")
	p.lapHas(t, "big.bin", "a big film")
	indexPics(t, p.lap, p.lapVol)
	close(nas.release)
	if _, err := SyncNode(context.Background(), p.lap, p.lapVol, p.nasNode, Options{}); err == nil {
		t.Fatal("the sync went through a lost connection")
	}
	nas.lost.Store(false)
	return p
}

func TestAPushClaimsNothingOfAPartialSync(t *testing.T) {
	p := setupPeerWord(t)
	p.lapAdds(t, "old.txt", "old photo")
	indexPics(t, p.nas, p.nasVol)
	p.blockDocs(t)
	p.lapHas(t, "plain.txt", "plain words")
	p.lapSendsBlocked(t)
	p.requireNotAtOffsite(t, "after a partial sync", 2)

	if err := os.Remove(filepath.Join(p.nasVol.Path, "docs")); err != nil {
		t.Fatal(err)
	}
	p.lapAdds(t, "next.txt", "next photo")
	p.requireNotAtOffsite(t, "after a sync that finished", 0)
}

func TestAPartialSyncAfterADroppedOneClaimsNeither(t *testing.T) {
	p := setupDropped(t)
	p.blockDocs(t)
	p.lapHas(t, "next.txt", "next photo")
	p.lapSendsBlocked(t)
	p.requireNotAtOffsite(t, "after the partial sync", 4)
}

func TestAMovedFileOfADroppedSyncStaysUnclaimed(t *testing.T) {
	p := setupDropped(t)
	p.blockDocs(t)
	p.lapSendsBlocked(t)
	if err := os.Rename(filepath.Join(p.nasVol.Path, "small.txt"), filepath.Join(p.nasVol.Path, "moved.txt")); err != nil {
		t.Fatal(err)
	}
	indexPics(t, p.nas, p.nasVol)
	p.requireNotAtOffsite(t, "after nas moved the file", 3)
}

// TestAnUnfinishedCopyOfWhatNasHadTakesNoClaimBack: a dropped sync which only
// copies content that nas already had leaves nas claiming as much as before, of
// the laptop's files and of its own. The film is missing at offsite, and so are
// the laptop's two copies of nas's own file, one of them fetched by that sync.
func TestAnUnfinishedCopyOfWhatNasHadTakesNoClaimBack(t *testing.T) {
	ctx := context.Background()
	p := setupPeerWord(t)
	nas := p.loseNasAt(t, "a big film")
	p.lapAdds(t, "old.txt", "old photo")
	p.lapAdds(t, "newer.txt", "newer photo")
	if err := os.WriteFile(filepath.Join(p.nasVol.Path, "own.txt"), []byte("the hub's own"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexPics(t, p.nas, p.nasVol)
	p.requireNotAtOffsite(t, "before", 0)
	vol, err := p.nas.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	self, err := p.nas.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before, err := p.nas.PresentOriginMaxima(ctx, vol.ID, self.ID)
	if err != nil || len(before) != 2 {
		t.Fatalf("claim before = %+v, %v; want the laptop's and nas's own", before, err)
	}

	p.lapHas(t, "old-again.txt", "old photo")
	p.lapHas(t, "own-copy.txt", "the hub's own")
	p.lapHas(t, "big.bin", "a big film")
	indexPics(t, p.lap, p.lapVol)
	close(nas.release)
	if _, err := SyncNode(ctx, p.lap, p.lapVol, p.nasNode, Options{}); err == nil {
		t.Fatal("the sync went through a lost connection")
	}
	nas.lost.Store(false)

	after, err := p.nas.PresentOriginMaxima(ctx, vol.ID, self.ID)
	if err != nil || !slices.Equal(after, before) {
		t.Errorf("claim after the dropped copies = %+v, %v; want %+v", after, err, before)
	}
	p.requireNotAtOffsite(t, "after the dropped copies", 3)
}
