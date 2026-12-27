package sync

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/syncproto"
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
