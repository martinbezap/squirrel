package agent

import (
	"context"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

func heldFileOf(path, body string) syncproto.HeldFile {
	digest := blake3.Sum256([]byte(body))
	return syncproto.HeldFile{Path: path, Blake3Hex: hex.EncodeToString(digest[:])}
}

func writeAll(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// touch gives the file a time that differs from the indexed one.
func touch(t *testing.T, path string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

// heldServer indexes one file per case and then changes the disk under the
// index.
func heldServer(t *testing.T) *Server {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	srv := newTestServer(t, Config{Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{
		"pics":  {Name: "pics", Path: root},
		"empty": {Name: "empty", Path: t.TempDir()},
	}})})
	files := map[string]string{}
	for _, name := range []string{"kept", "touched", "rewritten", "grown", "folder", "gone", "freed", "missing", "linked/in"} {
		files[name] = "bytes of " + name
	}
	writeAll(t, root, files)
	indexHeld := func() {
		if _, err := index.Index(ctx, srv.store, root, index.Options{Name: "pics"}); err != nil {
			t.Fatalf("index: %v", err)
		}
	}
	indexHeld()
	if err := os.Remove(filepath.Join(root, "missing")); err != nil {
		t.Fatal(err)
	}
	indexHeld()
	markFreed(t, srv, "freed")

	for _, name := range []string{"gone", "folder"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeAll(t, root, map[string]string{"rewritten": "BYTES OF REWRITTEN", "grown": "bytes of grown, and more"})
	touch(t, filepath.Join(root, "rewritten"))
	touch(t, filepath.Join(root, "touched"))
	outside := t.TempDir()
	writeAll(t, outside, map[string]string{"in": "bytes of linked/in"})
	if err := os.RemoveAll(filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	return srv
}

func markFreed(t *testing.T, srv *Server, rel string) {
	t.Helper()
	ctx := context.Background()
	v, err := srv.store.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	row, err := srv.store.GetByPath(ctx, v.ID, rel)
	if err != nil {
		t.Fatal(err)
	}
	runID := beginOffload(t, srv)
	if err := srv.store.MarkOffloaded(ctx, v.ID, rel, row.ContentID, runID); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.FinishRun(ctx, runID, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
}

func beginOffload(t *testing.T, srv *Server) int64 {
	t.Helper()
	ctx := context.Background()
	v, err := srv.store.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	runID, blocker, err := srv.store.BeginOffloadRunIfClear(ctx, v.ID)
	if err != nil || blocker != nil {
		t.Fatalf("begin offload: blocker %+v, %v", blocker, err)
	}
	return runID
}

func TestHeldAnswers(t *testing.T) {
	srv := heldServer(t)
	const changed = "the file on its disk changed since it was indexed"
	cases := []struct {
		file syncproto.HeldFile
		why  string
	}{
		{heldFileOf("kept", "bytes of kept"), ""},
		{heldFileOf("touched", "bytes of touched"), ""},
		{heldFileOf("rewritten", "bytes of rewritten"), changed},
		{heldFileOf("grown", "bytes of grown"), changed},
		{heldFileOf("folder", "bytes of folder"), changed},
		{heldFileOf("gone", "bytes of gone"), "the file is gone from its disk"},
		{heldFileOf("freed", "bytes of freed"), "it freed the file itself"},
		{heldFileOf("missing", "bytes of missing"), "its index marks the file missing"},
		{heldFileOf("kept", "other bytes"), "it has other content at this path"},
		{heldFileOf("never", "bytes of never"), "its index has no file at this path"},
	}
	req := syncproto.HeldRequest{Volume: "pics"}
	for _, c := range cases {
		req.Files = append(req.Files, c.file)
	}
	req.Files = append(req.Files, heldFileOf("linked/in", "bytes of linked/in"))

	var resp syncproto.HeldResponse
	if code := postJSON(t, srv, "/v1/sync/held", "test-token", req, &resp); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(resp.Answers) != len(req.Files) {
		t.Fatalf("answers = %d, want %d", len(resp.Answers), len(req.Files))
	}
	for i, c := range cases {
		if got := resp.Answers[i]; got.Held != (c.why == "") || got.Why != c.why {
			t.Errorf("%s: answer %+v, want why %q", c.file.Path, got, c.why)
		}
	}
	if got := resp.Answers[len(cases)]; got.Held {
		t.Errorf("a file behind a link out of the volume reads held: %+v", got)
	}

	beginOffload(t, srv)
	var freeing syncproto.HeldResponse
	req = syncproto.HeldRequest{Volume: "pics", Files: []syncproto.HeldFile{heldFileOf("kept", "bytes of kept")}}
	postJSON(t, srv, "/v1/sync/held", "test-token", req, &freeing)
	if want := []syncproto.HeldAnswer{{Why: syncproto.HeldWhyFreeing}}; !slices.Equal(freeing.Answers, want) {
		t.Errorf("during an offload: answers %+v, want %+v", freeing.Answers, want)
	}

	var unindexed syncproto.HeldResponse
	req = syncproto.HeldRequest{Volume: "empty", Files: []syncproto.HeldFile{heldFileOf("a", "a")}}
	postJSON(t, srv, "/v1/sync/held", "test-token", req, &unindexed)
	want := []syncproto.HeldAnswer{{Why: "it has no index of this volume"}}
	if !slices.Equal(unindexed.Answers, want) {
		t.Errorf("unindexed volume: answers %+v, want %+v", unindexed.Answers, want)
	}
}

func TestHeldRefusesBadRequests(t *testing.T) {
	srv := heldServer(t)
	cases := []struct {
		volume string
		file   syncproto.HeldFile
		want   int
	}{
		{"pics", heldFileOf("../outside", "x"), http.StatusBadRequest},
		{"pics", heldFileOf(HistoryDirName+"/x", "x"), http.StatusBadRequest},
		{"pics", syncproto.HeldFile{Path: "kept", Blake3Hex: "abc"}, http.StatusBadRequest},
		{"unknown", heldFileOf("kept", "bytes of kept"), http.StatusNotFound},
	}
	for _, c := range cases {
		req := syncproto.HeldRequest{Volume: c.volume, Files: []syncproto.HeldFile{c.file}}
		if code := postJSON(t, srv, "/v1/sync/held", "test-token", req, nil); code != c.want {
			t.Errorf("%s %+v: status = %d, want %d", c.volume, c.file, code, c.want)
		}
	}
}
