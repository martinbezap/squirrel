package agent

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/syncproto"
)

func TestAFolderWithoutAModeIsRefused(t *testing.T) {
	srv := newTestServer(t, Config{Live: config.NewLive(&config.Config{
		Path: "/etc/squirrel.toml",
		Volumes: map[string]*config.Volume{
			"pics": {Name: "pics", Path: t.TempDir()}, "docs": {Name: "docs", Path: t.TempDir(), Mode: mutable},
		},
	})})
	begin := func(volume string) (int, string) {
		return call(t, srv, "/v1/sync/begin", syncproto.BeginRequest{Volume: volume, InitiatorNodeName: "laptop",
			InitiatorRunID: 1, ProtocolVersion: syncproto.ProtocolVersion})
	}
	list := func(volume string) (int, string) {
		return call(t, srv, "/v1/sync/files", syncproto.FilesRequest{Volume: volume, Node: "laptop",
			ProtocolVersion: syncproto.ProtocolVersion, Folders: []syncproto.KnownFolder{{}}})
	}
	for name, ask := range map[string]func(string) (int, string){"begin": begin, "list": list} {
		code, body := ask("pics")
		if code != http.StatusConflict || !strings.Contains(body, "has no mode for pics") ||
			!strings.Contains(body, "[volumes.pics]") || !strings.Contains(body, "/etc/squirrel.toml") {
			t.Errorf("%s of a folder without a mode = %d %s", name, code, body)
		}
		if code, body := ask("docs"); code != http.StatusOK {
			t.Errorf("%s of a mutable folder = %d %s", name, code, body)
		}
	}
	if code, body := call(t, srv, "/v1/sync/files", syncproto.FilesRequest{Volume: "pics", Node: "laptop"}); code != http.StatusOK {
		t.Errorf("the list for a restore of a folder without a mode = %d %s", code, body)
	}
}
