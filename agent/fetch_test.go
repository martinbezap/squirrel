package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// fetch asks srv for the content of body and returns the status and the reply.
func fetch(t *testing.T, srv *Server, volume, body string) (int, string) {
	t.Helper()
	digest := blake3.Sum256([]byte(body))
	encoded, err := json.Marshal(syncproto.FetchRequest{Volume: volume, Blake3Hex: hex.EncodeToString(digest[:])})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/sync/fetch", strings.NewReader(string(encoded)))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestFetchSendsOnlyWhatTheDiskStillHolds(t *testing.T) {
	srv := heldServer(t)

	for _, body := range []string{"bytes of kept", "bytes of touched"} {
		if code, got := fetch(t, srv, "pics", body); code != http.StatusOK || got != body {
			t.Errorf("fetch %q = %d %q", body, code, got)
		}
	}
	for body, why := range map[string]string{
		"bytes of rewritten": "changed since it was indexed",
		"bytes of gone":      "gone from its disk",
		"bytes of freed":     "no file with this content",
		"bytes of missing":   "no file with this content",
		"bytes of never":     "no file with this content",
	} {
		if code, got := fetch(t, srv, "pics", body); code != http.StatusGone || !strings.Contains(got, why) {
			t.Errorf("fetch %q = %d %q, want 410 saying %q", body, code, got, why)
		}
	}
	if code, got := fetch(t, srv, "pics", "bytes of linked/in"); code != http.StatusUnprocessableEntity || !strings.Contains(got, "can't look at the file") {
		t.Errorf("fetch through a link which leads out = %d %q", code, got)
	}
	if code, got := fetch(t, srv, "unknown", "bytes of kept"); code != http.StatusNotFound || !strings.Contains(got, `"error"`) {
		t.Errorf("fetch of an unknown folder = %d %q", code, got)
	}
}

// TestAFolderWithoutItsMarkerLacksNothing: its disk may not be mounted, so the
// asker isn't told to give a file up.
func TestAFolderWithoutItsMarkerLacksNothing(t *testing.T) {
	srv := heldServer(t)
	root := srv.cfg.Live.Get().Volumes["pics"].Path
	if err := os.Remove(volmark.Path(root)); err != nil {
		t.Fatal(err)
	}

	if code, got := fetch(t, srv, "pics", "bytes of gone"); code != http.StatusInternalServerError || !strings.Contains(got, "mount the disk") {
		t.Errorf("fetch of a file that is gone = %d %q", code, got)
	}
	if code, got := fetch(t, srv, "pics", "bytes of kept"); code != http.StatusOK || got != "bytes of kept" {
		t.Errorf("fetch of a file that is there = %d %q", code, got)
	}
}

// TestFetchFindsContentAtAnotherPath: the path comes from the hub's index, so a
// renamed file and a second copy are found.
func TestFetchFindsContentAtAnotherPath(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	srv := newTestServer(t, Config{Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{
		"pics": {Name: "pics", Path: root},
	}})})
	writeAll(t, root, map[string]string{"a.txt": "one", "z/copy.txt": "one"})
	indexAll := func() {
		if _, err := index.Index(ctx, srv.store, root, index.Options{Name: "pics"}); err != nil {
			t.Fatal(err)
		}
	}
	indexAll()
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}

	if code, got := fetch(t, srv, "pics", "one"); code != http.StatusOK || got != "one" {
		t.Errorf("fetch with the first copy gone = %d %q", code, got)
	}
}

func TestFilesListsWhatTheHubHolds(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	srv := newTestServer(t, Config{
		PeerTokens: map[string]string{"laptop-token": "laptop"},
		Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{
			"pics": {Name: "pics", Path: root}, "empty": {Name: "empty", Path: t.TempDir()},
		}}),
	})
	writeAll(t, root, map[string]string{"local.txt": "local", "freed": "freed", "lost.txt": "lost",
		HistoryDirName + "/run-1/old.txt": "old"})
	indexAll := func() {
		if _, err := index.Index(ctx, srv.store, root, index.Options{Name: "pics"}); err != nil {
			t.Fatal(err)
		}
	}
	indexAll()
	if err := os.Remove(filepath.Join(root, "lost.txt")); err != nil {
		t.Fatal(err)
	}
	indexAll()
	markFreed(t, srv, "freed")
	delivered := deliver(t, srv, "laptop", "from-laptop.txt", "laptop bytes")

	list := func(token, node, volume string) syncproto.FilesResponse {
		t.Helper()
		var resp syncproto.FilesResponse
		if code := postJSON(t, srv, "/v1/sync/files", token, syncproto.FilesRequest{Volume: volume, Node: node}, &resp); code != http.StatusOK {
			t.Fatalf("files = %d", code)
		}
		return resp
	}
	paths := func(r syncproto.FilesResponse) (all, mine []string) {
		for _, f := range r.Files {
			all = append(all, f.Path)
			if f.AskerRunID != 0 {
				mine = append(mine, f.Path)
			}
		}
		return all, mine
	}

	resp := list("test-token", "laptop", "pics")
	all, mine := paths(resp)
	if want := []string{"freed", "from-laptop.txt", "local.txt"}; !slices.Equal(all, want) {
		t.Errorf("files = %v, want %v", all, want)
	}
	if !slices.Equal(mine, []string{"from-laptop.txt"}) || resp.Missing != 1 {
		t.Errorf("delivered = %v, missing = %d", mine, resp.Missing)
	}
	if f := resp.Files[1]; f.Blake3Hex != blakeHex([]byte("laptop bytes")) || f.SizeBytes != 12 || f.MtimeNs != delivered {
		t.Errorf("entry = %+v", f)
	}
	if _, mine := paths(list("laptop-token", "someone-else", "pics")); !slices.Equal(mine, []string{"from-laptop.txt"}) {
		t.Errorf("the token's name counts, delivered = %v", mine)
	}
	if _, mine := paths(list("test-token", "stranger", "pics")); len(mine) != 0 {
		t.Errorf("delivered to a stranger = %v", mine)
	}
	// Offloaded here, the row's status is the hub's own run, so the run that first
	// recorded it counts.
	markFreed(t, srv, "from-laptop.txt")
	if f := list("test-token", "laptop", "pics").Files[1]; f.Path != "from-laptop.txt" || f.AskerRunID != 1 {
		t.Errorf("entry of an offloaded delivery = %+v, want the laptop's run 1", f)
	}
	if got := list("test-token", "laptop", "empty"); len(got.Files) != 0 || got.Missing != 0 {
		t.Errorf("a folder never indexed = %+v", got)
	}
	if code := postJSON(t, srv, "/v1/sync/files", "test-token", syncproto.FilesRequest{Volume: "unknown"}, nil); code != http.StatusNotFound {
		t.Errorf("unknown folder = %d", code)
	}
}

// deliver records path as a sync from peer does and returns its time.
func deliver(t *testing.T, srv *Server, peer, path, body string) int64 {
	t.Helper()
	ctx := context.Background()
	v, err := srv.store.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	node, err := srv.store.GetOrCreatePeerNode(ctx, peer, "peer://"+peer, false)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := srv.store.BeginPeerSyncRun(ctx, v.ID, node.ID, 1, peer)
	if err != nil {
		t.Fatal(err)
	}
	digest := blake3.Sum256([]byte(body))
	row := store.FileRow{
		VolumeID: v.ID, Path: path, Blake3: digest[:], SizeBytes: int64(len(body)), MtimeNs: 12345,
		Status: store.StatusPresent, FirstSeenRunID: runID, LastSeenRunID: runID, IndexedAtNs: store.NowNs(),
	}
	if err := srv.store.Upsert(ctx, row, &store.Provenance{NodeID: node.ID, RunID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.FinishRun(ctx, runID, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatal(err)
	}
	return row.MtimeNs
}
