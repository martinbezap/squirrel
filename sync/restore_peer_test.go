package sync

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

func TestDownloadBreaksOffASilentBody(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "half ")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := newNodeClient(&config.Node{Name: "hub", Endpoint: endpoint, Token: "t"})
	client.stallTimeout = 100 * time.Millisecond

	body, err := client.download(t.Context(), "/v1/sync/fetch", syncproto.FetchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if string(got) != "half " || err == nil || !errors.Is(body.failed, errNodeTransfer) {
		t.Fatalf("read %q, err %v, failed %v", got, err, body.failed)
	}
}

// TestRestoreNamesAPathItMustNotWrite pins that a path into what squirrel keeps
// in the folder fails that one file, and the rest of the list comes back.
func TestRestoreNamesAPathItMustNotWrite(t *testing.T) {
	const content, forbidden = "a file of the folder", ".Squirrel-History/x"
	entry := func(rel string) syncproto.FileEntry {
		return syncproto.FileEntry{Path: rel, Blake3Hex: hex.EncodeToString(blake3Of(content)), SizeBytes: int64(len(content))}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sync/files" {
			_ = json.NewEncoder(w).Encode(syncproto.FilesResponse{Files: []syncproto.FileEntry{entry(forbidden), entry("kept")}})
			return
		}
		_, _ = io.WriteString(w, content)
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := openStoreWithName(t, filepath.Join(t.TempDir(), "index.db"), "lap")
	vol := &config.Volume{Name: "pics", Path: filepath.Join(t.TempDir(), "pics")}

	rep, err := RestoreFromNode(t.Context(), s, vol, &config.Node{Name: "hub", Endpoint: endpoint}, RestoreOptions{})

	if err == nil || rep.Transfer.Transferred != 1 || rep.Transfer.Errors != 1 || rep.Transfer.FailedFiles[0].Object != forbidden {
		t.Fatalf("restore = (%+v, %v), want the one path named as failed", rep.Transfer, err)
	}
	onlyFiles(t, vol.Path, volmark.MarkerName, "kept")
}
