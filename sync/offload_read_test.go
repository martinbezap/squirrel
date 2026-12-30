package sync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/syncproto"
)

// TestOffloadKeepsAFileThatIsDamagedOnTheHub, under its recorded size and time.
// A dry run reads nothing and would free it.
func TestOffloadKeepsAFileThatIsDamagedOnTheHub(t *testing.T) {
	f, laptop, _ := pair(t)
	laptop.vol.OffloadRequires = []string{"hub"}
	f.hub.damage(t, "plan.txt")

	if got := laptop.offloads(t, true, "plan.txt")["plan.txt"]; got != "offloaded" {
		t.Errorf("a dry run says %q, want it to go by size and time", got)
	}
	rep, err := offload.Offload(context.Background(), laptop.store, laptop.vol.Path, offload.Options{
		Name: "pics", Paths: []string{"plan.txt"}, Require: laptop.vol.OffloadRequires,
		Machines: map[string]offload.AskHeld{"hub": HeldAsker(f.node)},
	})
	if err != nil || len(rep.Results) != 1 {
		t.Fatalf("offload = %+v, %v", rep.Results, err)
	}
	failures := rep.Results[0].Failures
	if rep.Offloaded != 0 || len(failures) != 1 || !strings.Contains(failures[0].Detail, "the file is damaged") {
		t.Errorf("offloaded %d with %+v, want the damaged copy named", rep.Offloaded, failures)
	}
	laptop.requireFiles(t, map[string]string{"plan.txt": "plan"})
}

// TestAQuestionWithReadWaitsForTheBytes: a hub takes longer than the stall
// bound, and the files are large enough to give it that long.
func TestAQuestionWithReadWaitsForTheBytes(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"answers":[{"held":true}]}`))
	}))
	defer hub.Close()
	endpoint, err := url.Parse(hub.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := newNodeClient(&config.Node{Name: "hub", Endpoint: endpoint})
	client.stallTimeout = 50 * time.Millisecond
	ask := heldAsker(client)
	req := syncproto.HeldRequest{Volume: "pics", Read: true, Files: []syncproto.HeldFile{{Path: "a"}}}

	if _, err := ask(t.Context(), req); !errors.Is(err, syncproto.ErrReadNotFinished) {
		t.Errorf("err = %v, want the read that did not finish", err)
	}
	req.ReadBytes = 2 * minReceiverBytesPerSecond
	answers, err := ask(t.Context(), req)
	if err != nil || len(answers) != 1 || !answers[0].Held {
		t.Errorf("answers = %+v, %v; want the answer waited for", answers, err)
	}
}
