package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// TestNodeSyncRefusedCloseFailsTheRun pins that a push whose commit the peer
// refuses, as it does after ending the session, is recorded as failed. A
// successful run would count as a push of the whole folder.
func TestNodeSyncRefusedCloseFailsTheRun(t *testing.T) {
	f := setupNodeFixture(t)
	if err := os.WriteFile(filepath.Join(f.initVol.Path, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.indexInitiator(t)
	receiver := f.server.Config.Handler
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/sync/close" {
			http.Error(w, "no session for receiver_run_id", http.StatusNotFound)
			return
		}
		receiver.ServeHTTP(w, req)
	}))
	t.Cleanup(front.Close)
	endpoint, err := url.Parse(front.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.node.Endpoint = endpoint

	rep, err := SyncNode(context.Background(), f.initStore, f.initVol, f.node, Options{})
	if err == nil {
		t.Fatal("SyncNode succeeded although the peer refused the close")
	}
	run, err := f.initStore.GetRun(context.Background(), rep.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunStatusFailed || rep.Verification.Verified() {
		t.Fatalf("run status = %q, verified = %v, want a failed and unverified run", run.Status, rep.Verification.Verified())
	}
}
