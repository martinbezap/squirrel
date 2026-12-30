package sync

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// requiringNas is a laptop that requires nas before it frees a file, asks it
// for real, and has sent it a.txt.
func requiringNas(t *testing.T) *peerWord {
	t.Helper()
	p := setupPeerWord(t)
	p.lapVol.OffloadRequires = []string{"nas"}
	p.machines = map[string]offload.AskHeld{"nas": HeldAsker(p.nasNode)}
	p.lapAdds(t, "a.txt", "a photo")
	return p
}

// requireRefusal offloads a.txt and requires it kept by one refusal of this
// kind.
func (p *peerWord) requireRefusal(t *testing.T, kind offload.FailureKind) offload.Failure {
	t.Helper()
	const rel = "a.txt"
	res := p.offload(t, rel)
	if _, err := os.Lstat(filepath.Join(p.lapVol.Path, rel)); err != nil {
		t.Fatalf("offload deleted %s: %v", rel, err)
	}
	if res.Outcome != offload.OutcomeNotDurable || len(res.Failures) != 1 || res.Failures[0].Kind != kind {
		t.Fatalf("offload %s = %+v, want one %s refusal", rel, res, kind)
	}
	return res.Failures[0]
}

func nasRemoves(t *testing.T, p *peerWord) {
	t.Helper()
	if err := os.Remove(filepath.Join(p.nasVol.Path, "a.txt")); err != nil {
		t.Fatal(err)
	}
}

func nasRewrites(t *testing.T, p *peerWord) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.nasVol.Path, "a.txt"), []byte("edited on the nas"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func nasMoves(t *testing.T, p *peerWord) {
	t.Helper()
	if err := os.Rename(filepath.Join(p.nasVol.Path, "a.txt"), filepath.Join(p.nasVol.Path, "moved.txt")); err != nil {
		t.Fatal(err)
	}
}

func thenIndexed(lose func(*testing.T, *peerWord)) func(*testing.T, *peerWord) {
	return func(t *testing.T, p *peerWord) {
		t.Helper()
		lose(t, p)
		indexPics(t, p.nas, p.nasVol)
	}
}

// nasFrees has nas offload a.txt on the proof of its own push to offsite.
func nasFrees(t *testing.T, p *peerWord) {
	t.Helper()
	p.nasPushes(t)
	rep, err := offload.Offload(context.Background(), p.nas, p.nasVol.Path, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"a.txt"}, Require: []string{"offsite"}, RequireDests: declared(p.offsite), Looks: looking(declared(p.offsite), p.nasVol.Path),
	})
	if err != nil || rep.Offloaded != 1 {
		t.Fatalf("offload on nas: results=%+v err=%v", rep.Results, err)
	}
}

// TestOffloadKeepsFileUntilThePeerHasItAgain: each way nas can lose a.txt keeps
// it on the laptop, and what the refusal advises brings it back: nas indexes and
// the laptop syncs. An edit made on nas replaces the file, whose old version only
// the laptop still has, and which therefore stays there in the history.
func TestOffloadKeepsFileUntilThePeerHasItAgain(t *testing.T) {
	const (
		gone    = "the file is gone from its disk"
		missing = "its index marks the file missing"
	)
	cases := []struct {
		name  string
		lose  func(*testing.T, *peerWord)
		why   string
		newer bool
	}{
		{"deleted", nasRemoves, gone, false},
		{"deleted and indexed", thenIndexed(nasRemoves), missing, false},
		{"changed", nasRewrites, "the file on its disk changed since it was indexed", true},
		{"changed and indexed", thenIndexed(nasRewrites), "it has other content at this path", true},
		{"damaged and indexed", thenIndexed(nasDamages), "it has other content at this path", false},
		{"moved", nasMoves, gone, false},
		{"moved and indexed", thenIndexed(nasMoves), syncproto.HeldWhyMoved, false},
		{"freed by nas", nasFrees, "it offloaded the file itself", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := requiringNas(t)
			c.lose(t, p)
			if f := p.requireRefusal(t, offload.FailureNotHeld); f.Detail != c.why {
				t.Errorf("why = %q, want %q", f.Detail, c.why)
			}

			indexPics(t, p.nas, p.nasVol)
			rep, err := SyncNode(context.Background(), p.lap, p.lapVol, p.nasNode, Options{})
			if c.newer {
				if err != nil || !slices.Equal(rep.Fetch.Replaced, []string{"a.txt"}) || stays(rep) == "" {
					t.Fatalf("sync to nas: fetch=%+v warnings=%q err=%v, want a.txt replaced and its old version kept", rep.Fetch, rep.Warnings, err)
				}
				old := filepath.Join(p.lapVol.Path, HistoryDirName, fmt.Sprintf("run-%d", rep.RunID), "a.txt")
				if got, err := os.ReadFile(old); err != nil || string(got) != "a photo" {
					t.Errorf("the laptop's history holds %q, %v; want the photo", got, err)
				}
				p.requireKept(t, "a.txt")
				return
			}
			if err != nil || rep.Status != store.RunStatusSuccess {
				t.Fatalf("sync to nas: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
			}
			if res := p.offload(t, "a.txt"); res.Outcome != offload.OutcomeOffloaded {
				t.Fatalf("offload after the sync = %+v, want it offloaded", res)
			}
			if got, err := os.ReadFile(filepath.Join(p.nasVol.Path, "a.txt")); err != nil || string(got) != "a photo" {
				t.Fatalf("nas holds %q, %v; want the photo", got, err)
			}
		})
	}
}

// TestOffloadKeepsFileGoneFromThePeersDisk: nas has not indexed since the file
// was deleted, so another sync sends nothing and the file stays.
func TestOffloadKeepsFileGoneFromThePeersDisk(t *testing.T) {
	p := requiringNas(t)
	nasRemoves(t, p)
	p.lapAdds(t, "b.txt", "another photo")

	p.requireRefusal(t, offload.FailureNotHeld)
}

// serveLap serves the laptop's own agent, as another machine dials it.
func (p *peerWord) serveLap(t *testing.T) *config.Node {
	t.Helper()
	return serveNode(t, "lap", p.lap, &config.Config{Volumes: map[string]*config.Volume{"pics": p.lapVol}})
}

// TestOffloadKeepsACopyWhenTwoMachinesRequireEachOther: nas offloads the same
// file after it has answered the laptop and before the laptop deletes.
func TestOffloadKeepsACopyWhenTwoMachinesRequireEachOther(t *testing.T) {
	p := requiringNas(t)
	ctx := context.Background()
	lapNode := p.serveLap(t)
	indexPics(t, p.nas, p.nasVol)
	if _, err := SyncNode(ctx, p.nas, p.nasVol, lapNode, Options{}); err != nil {
		t.Fatalf("sync nas to lap: %v", err)
	}
	var onNas offload.Report
	p.machines["nas"] = func(ctx context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
		answers, err := HeldAsker(p.nasNode)(ctx, req)
		if err != nil {
			return nil, err
		}
		onNas, err = offload.Offload(ctx, p.nas, p.nasVol.Path, offload.Options{KeyRefusal: everyKeyChecked,
			Name: "pics", Paths: []string{"a.txt"}, Require: []string{"lap"},
			Machines: map[string]offload.AskHeld{"lap": HeldAsker(lapNode)},
		})
		return answers, err
	}

	p.offload(t, "a.txt")

	_, onLapErr := os.Lstat(filepath.Join(p.lapVol.Path, "a.txt"))
	_, onNasErr := os.Lstat(filepath.Join(p.nasVol.Path, "a.txt"))
	if onLapErr != nil && onNasErr != nil {
		t.Fatalf("both machines freed a.txt: %v; %v", onLapErr, onNasErr)
	}
	if len(onNas.Results) != 1 || len(onNas.Results[0].Failures) != 1 || onNas.Results[0].Failures[0].Detail != syncproto.HeldWhyFreeing {
		t.Errorf("offload on nas = %+v, want it refused while the laptop frees", onNas.Results)
	}
}

// TestOffloadFreesNothingWhenTheAddressLeadsBackHere: the address of nas reaches
// the laptop's own agent, which has every file the laptop asks about.
func TestOffloadFreesNothingWhenTheAddressLeadsBackHere(t *testing.T) {
	p := requiringNas(t)
	p.machines["nas"] = HeldAsker(p.serveLap(t))

	if f := p.requireRefusal(t, offload.FailureNotHeld); f.Detail != syncproto.HeldWhyFreeing {
		t.Errorf("why = %q, want %q", f.Detail, syncproto.HeldWhyFreeing)
	}
}

// TestOffloadKeepsFileWhenThePeersFolderIsThisOne: the folder of nas is a link
// to the laptop's, so nas finds the very file that is about to go.
func TestOffloadKeepsFileWhenThePeersFolderIsThisOne(t *testing.T) {
	p := requiringNas(t)
	link := &config.Volume{Name: "pics", Path: filepath.Join(t.TempDir(), "pics")}
	if err := os.Symlink(p.lapVol.Path, link.Path); err != nil {
		t.Fatal(err)
	}
	nas := openStoreWithName(t, filepath.Join(t.TempDir(), "same.db"), "nas")
	indexPics(t, nas, link)
	p.machines["nas"] = HeldAsker(serveNode(t, "nas", nas, &config.Config{Volumes: map[string]*config.Volume{"pics": link}}))

	if f := p.requireRefusal(t, offload.FailureNotHeld); !strings.Contains(f.Summary, "looks at this very folder") {
		t.Errorf("refusal = %q, want the same folder", f.Summary)
	}
	if left, err := filepath.Glob(filepath.Join(p.lapVol.Path, volmark.ProbePrefix+"*")); err != nil || len(left) != 0 {
		t.Errorf("probe folders left: %v, %v", left, err)
	}
}

// TestOffloadFreesFileThePeerOnlyTouched: the same bytes under a new time are
// held, so a time alone never refuses a file for good.
func TestOffloadFreesFileThePeerOnlyTouched(t *testing.T) {
	p := requiringNas(t)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(p.nasVol.Path, "a.txt"), later, later); err != nil {
		t.Fatal(err)
	}

	if res := p.offload(t, "a.txt"); res.Outcome != offload.OutcomeOffloaded {
		t.Fatalf("offload a.txt = %+v, want it offloaded", res)
	}
}

// TestOffloadKeepsFileWhenThePeerGivesNoAnswer: a machine that is down, and one
// that runs without the request.
func TestOffloadKeepsFileWhenThePeerGivesNoAnswer(t *testing.T) {
	down := httptest.NewServer(nil)
	down.Close()
	older := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(older.Close)
	cases := []struct{ name, endpoint, summary, detail string }{
		{"down", down.URL, "nas can't be reached, so nothing is freed on its proof", "connect"},
		{"older", older.URL, "nas gave no answer about the files it still has", "/v1/sync/held: status 404"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := requiringNas(t)
			endpoint, err := url.Parse(c.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			p.machines["nas"] = HeldAsker(&config.Node{Name: "nas", Endpoint: endpoint, Token: "test-token"})

			f := p.requireRefusal(t, offload.FailureNoAnswer)
			if !strings.Contains(f.Summary, c.summary) || !strings.Contains(f.Detail, c.detail) {
				t.Errorf("refusal = %q (%q), want %q (%q)", f.Summary, f.Detail, c.summary, c.detail)
			}
		})
	}
}

// TestOffloadDryRunAsksAndWritesNothing: a dry run refuses what a real run
// would, and neither machine gains a run.
func TestOffloadDryRunAsksAndWritesNothing(t *testing.T) {
	p := requiringNas(t)
	nasRemoves(t, p)
	ctx := context.Background()
	runs := func(s *store.Store) int {
		list, err := s.ListRuns(ctx, store.ListRunsOpts{})
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	lapRuns, nasRuns := runs(p.lap), runs(p.nas)

	rep, err := offload.Offload(ctx, p.lap, p.lapVol.Path, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"."}, Require: p.lapVol.OffloadRequires, Machines: p.machines, DryRun: true,
	})
	if err != nil || rep.NotDurable != 1 || rep.Offloaded != 0 {
		t.Fatalf("dry run: %+v, %v; want one refusal", rep.Results, err)
	}
	if runs(p.lap) != lapRuns || runs(p.nas) != nasRuns {
		t.Errorf("a dry run recorded a run")
	}
}

// A fresh machine under the name of the one synced to, at another address,
// holds nothing: offload keeps what only the old one got, and the next sync
// sends the new one every present file.
func TestOffloadAsksTheMachineNowUnderTheName(t *testing.T) {
	p := requiringNas(t)
	p.lapAdds(t, "b.txt", "a second photo")
	fresh := &config.Volume{Name: "pics", Path: t.TempDir(), Mode: mutable}
	p.nasNode = serveNode(t, "nas", openStoreWithName(t, filepath.Join(t.TempDir(), "fresh.db"), "nas"),
		&config.Config{Volumes: map[string]*config.Volume{"pics": fresh}})
	p.machines = map[string]offload.AskHeld{"nas": HeldAsker(p.nasNode)}
	p.requireKept(t, "a.txt")

	rep, err := SyncNode(context.Background(), p.lap, p.lapVol, p.nasNode, Options{})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync to the fresh machine: status=%q err=%v", rep.Status, err)
	}
	for _, rel := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(fresh.Path, rel)); err != nil {
			t.Errorf("%s did not arrive: %v", rel, err)
		}
	}
	nas, err := p.lap.GetNodeByName(context.Background(), "nas")
	if err != nil || nas.Endpoint.String != p.nasNode.Endpoint.String() {
		t.Errorf("stored address = %q, %v; want %s", nas.Endpoint.String, err, p.nasNode.Endpoint)
	}

	if err := os.Remove(filepath.Join(fresh.Path, "a.txt")); err != nil {
		t.Fatal(err)
	}
	p.requireRefusal(t, offload.FailureNotHeld)
	if res := p.offload(t, "b.txt"); res.Outcome != offload.OutcomeOffloaded {
		t.Errorf("offload of the file the fresh machine holds = %+v, want it freed", res)
	}
}
