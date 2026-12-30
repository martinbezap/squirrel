package agent

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// foldersServer serves the folder pics with one file in its root and one file
// in each of two folders below it, and the folder empty, which no run indexed.
func foldersServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	srv := newTestServer(t, Config{Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{
		"pics": {Name: "pics", Path: root, Mode: mutable}, "empty": {Name: "empty", Path: t.TempDir(), Mode: mutable},
	}})})
	writeAll(t, root, map[string]string{"cat.jpg": "a cat", "trips/dog.jpg": "a dog", "trips/2026/eel.jpg": "an eel", "freed.jpg": "freed"})
	if _, err := index.Index(t.Context(), srv.store, root, index.Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	markFreed(t, srv, "freed.jpg")
	return srv, root
}

func askFolders(t *testing.T, srv *Server, volume string, folders ...syncproto.KnownFolder) syncproto.FilesResponse {
	t.Helper()
	var resp syncproto.FilesResponse
	req := syncproto.FilesRequest{Volume: volume, Node: "laptop", ProtocolVersion: syncproto.ProtocolVersion, Folders: folders}
	if code := postJSON(t, srv, "/v1/sync/files", "test-token", req, &resp); code != http.StatusOK {
		t.Fatalf("files = %d", code)
	}
	return resp
}

func filePaths(resp syncproto.FilesResponse) []string {
	var out []string
	for _, f := range resp.Files {
		out = append(out, f.Path)
	}
	return out
}

// TestFilesOfFolders: the answer has each folder's digest and the present files
// directly in it, unless the asker knows them.
func TestFilesOfFolders(t *testing.T) {
	srv, _ := foldersServer(t)

	resp := askFolders(t, srv, "pics", syncproto.KnownFolder{}, syncproto.KnownFolder{Path: "trips"}, syncproto.KnownFolder{Path: "nowhere"})

	if got, want := filePaths(resp), []string{"cat.jpg", "trips/dog.jpg"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if len(resp.Folders) != 3 || !resp.Folders[0].Present || !resp.Folders[1].Present || resp.Folders[2].Present {
		t.Fatalf("folders = %+v, want two present and the last not", resp.Folders)
	}
	if c := resp.Folders[1].Children; len(c) != 1 || c[0].Name != "2026" || c[0].DeepHex == "" {
		t.Errorf("children of trips = %+v, want 2026 with its digest", c)
	}
	if f := resp.Files[0]; f.Blake3Hex != blakeHex([]byte("a cat")) || f.SizeBytes != 5 || f.MtimeNs == 0 {
		t.Errorf("entry = %+v", f)
	}

	known := syncproto.KnownFolder{Path: "trips", KnownHex: resp.Folders[1].ShallowHex}
	resp = askFolders(t, srv, "pics", known)
	if len(resp.Files) != 0 || len(resp.Folders[0].Children) != 1 {
		t.Errorf("a known folder = %+v, want its children and no file", resp)
	}
	if resp := askFolders(t, srv, "empty", syncproto.KnownFolder{}); len(resp.Files) != 0 || resp.Folders[0].Present {
		t.Errorf("a folder without an index = %+v", resp)
	}
}

func TestFilesOfFoldersRefuses(t *testing.T) {
	srv, root := foldersServer(t)
	refuse := func(name string, code int, want string, req syncproto.FilesRequest) {
		t.Helper()
		if got, body := call(t, srv, "/v1/sync/files", req); got != code || !strings.Contains(body, want) {
			t.Errorf("%s = %d %s, want %d saying %q", name, got, body, code, want)
		}
	}
	const version = syncproto.ProtocolVersion
	one := []syncproto.KnownFolder{{}}
	many := make([]syncproto.KnownFolder, syncproto.MaxFoldersPerRequest+1)
	for i := range many {
		many[i].Path = fmt.Sprint("folder-", i)
	}
	refuse("another protocol", http.StatusBadRequest, "install the same version of squirrel on both",
		syncproto.FilesRequest{Volume: "pics", Node: "laptop", ProtocolVersion: version - 1, Folders: one})
	refuse("too many folders", http.StatusBadRequest, "1000 is the most",
		syncproto.FilesRequest{Volume: "pics", Node: "laptop", ProtocolVersion: version, Folders: many})
	for _, p := range []string{"../out", "/abs", HistoryDirName, ConflictsDirName + "/run-1"} {
		refuse("path "+p, http.StatusBadRequest, "path",
			syncproto.FilesRequest{Volume: "pics", Node: "laptop", ProtocolVersion: version, Folders: []syncproto.KnownFolder{{Path: p}}})
	}
	refuse("an unknown volume", http.StatusNotFound, "not declared",
		syncproto.FilesRequest{Volume: "unknown", Node: "laptop", ProtocolVersion: version, Folders: one})
	if err := os.Remove(filepath.Join(root, volmark.MarkerName)); err != nil {
		t.Fatal(err)
	}
	refuse("a folder whose disk is away", http.StatusInternalServerError, "mount its disk",
		syncproto.FilesRequest{Volume: "pics", Node: "laptop", ProtocolVersion: version, Folders: one})
}

func TestBeginRefusesAnotherProtocol(t *testing.T) {
	srv, _ := foldersServer(t)
	for _, version := range []int{0, syncproto.ProtocolVersion - 1, syncproto.ProtocolVersion + 1} {
		code, body := call(t, srv, "/v1/sync/begin", syncproto.BeginRequest{
			ProtocolVersion: version, Volume: "pics", InitiatorNodeName: "laptop", InitiatorRunID: 1,
		})
		if code != http.StatusBadRequest || !strings.Contains(body, "install the same version of squirrel on both") {
			t.Errorf("begin with protocol %d = %d %s, want it refused", version, code, body)
		}
	}
}
