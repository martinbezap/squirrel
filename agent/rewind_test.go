package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// TestBeginRefusesARunNumberUsedBefore: a sender whose run number isn't above
// the last shared one is refused before it opens a session, and nothing of it
// is recorded.
func TestBeginRefusesARunNumberUsedBefore(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	begin := func(run int64) (int, string) {
		t.Helper()
		code, body := call(t, f.srv, "/v1/sync/begin", syncproto.BeginRequest{
			Volume: f.vol.Name, InitiatorNodeName: "peerA", InitiatorRunID: run,
			ProtocolVersion: syncproto.ProtocolVersionInlineTransfer,
		})
		if code == http.StatusOK {
			var resp syncproto.BeginResponse
			if err := json.Unmarshal([]byte(body), &resp); err != nil {
				t.Fatal(err)
			}
			f.closeFailed(t, resp.ReceiverRunID)
		}
		return code, body
	}
	runs := func() int {
		t.Helper()
		all, err := f.store.ListRuns(ctx, store.ListRunsOpts{})
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	before := runs()

	for _, run := range []int64{4, 5} {
		code, body := begin(run)
		if code != http.StatusConflict {
			t.Errorf("begin with run %d after 5 = %d (%s)", run, code, body)
		}
		for _, want := range []string{"squirrel db backup --to", "squirrel db restore", `node name \"peerA\"`} {
			if !strings.Contains(body, want) {
				t.Errorf("refusal %q lacks %q", body, want)
			}
		}
	}
	if got := runs(); got != before || len(f.openSessions()) != 0 {
		t.Errorf("a refused begin left %d runs, %d before, and sessions %v", got, before, f.openSessions())
	}
	if code, body := begin(6); code != http.StatusOK {
		t.Errorf("begin with run 6 = %d (%s)", code, body)
	}
}
