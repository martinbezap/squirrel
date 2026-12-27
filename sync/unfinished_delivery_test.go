package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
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
	rep, err := RunPair(ctx, p.nas, nil, Pair{Volume: p.nasVol, Destination: p.offsite}, Options{Init: true})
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
			_, err := p.nas.AbortRunningRuns(ctx, "killed")
			return err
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
