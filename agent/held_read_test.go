package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/syncproto"
)

// indexedServer has these files in its volume and its index, and logs into log.
func indexedServer(t *testing.T, files map[string]string) (srv *Server, root string, log *bytes.Buffer) {
	t.Helper()
	root, log = t.TempDir(), &bytes.Buffer{}
	srv = newTestServer(t, Config{
		Live:   config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"pics": {Name: "pics", Path: root}}}),
		Logger: slog.New(slog.NewTextHandler(log, nil)),
	})
	writeAll(t, root, files)
	if _, err := index.Index(t.Context(), srv.store, root, index.Options{Name: "pics"}); err != nil {
		t.Fatal(err)
	}
	return srv, root, log
}

// damage gives a file other bytes under the same size and time.
func damage(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("#"), int(info.Size())), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// TestOnlyAReadFindsDamage which kept size and time. The answer without one, which
// offload asks for, is as before, and the log names what the read found.
func TestOnlyAReadFindsDamage(t *testing.T) {
	srv, root, log := indexedServer(t, map[string]string{
		"good": "bytes of good", "touched": "bytes of touched", "damaged": "bytes of damaged",
		"here": "in two places", "there": "in two places", "bad here": "bad in two places", "bad there": "bad in two places",
	})
	touch(t, filepath.Join(root, "touched"))
	for _, name := range []string{"damaged", "here", "bad here", "bad there"} {
		damage(t, filepath.Join(root, name))
	}
	held := syncproto.HeldAnswer{Held: true}
	cases := []struct {
		file          syncproto.HeldFile
		without, with syncproto.HeldAnswer
	}{
		{heldFileOf("good", "bytes of good"), held, held},
		{heldFileOf("touched", "bytes of touched"), held, held},
		{heldFileOf("damaged", "bytes of damaged"), held, notHeld("the file is damaged")},
		{heldFileOf("here", "in two places"), held, notHeld(syncproto.HeldWhyMoved)},
		{heldFileOf("moved", "in two places"), notHeld(syncproto.HeldWhyMoved), notHeld(syncproto.HeldWhyMoved)},
		{heldFileOf("moved", "bytes of damaged"), notHeld(syncproto.HeldWhyMoved), notHeld("damaged: the file is damaged")},
		{heldFileOf("bad here", "bad in two places"), held, notHeld("bad there: the file is damaged")},
		{heldFileOf("moved", "never seen"), notHeld("its index has no file at this path"), notHeld("its index has no file at this path")},
	}
	for _, read := range []bool{false, true} {
		req := syncproto.HeldRequest{Volume: "pics", Read: read}
		for _, c := range cases {
			req.Files = append(req.Files, c.file)
		}
		var resp syncproto.HeldResponse
		postJSON(t, srv, "/v1/sync/held", "test-token", req, &resp)
		if len(resp.Answers) != len(cases) {
			t.Fatalf("read %v: %d answers, want %d", read, len(resp.Answers), len(cases))
		}
		for i, c := range cases {
			want := c.without
			if read {
				want = c.with
			}
			if got := resp.Answers[i]; got.Held != want.Held || !strings.HasPrefix(got.Why, want.Why) || got.Why != "" && want.Why == "" {
				t.Errorf("read %v, %s: answer %+v, want %+v", read, c.file.Path, got, want)
			}
		}
		if logged := strings.Contains(log.String(), "path=damaged"); logged != read {
			t.Errorf("read %v: the log names the damaged file: %v\n%s", read, logged, log)
		}
	}
}

// TestAReadThatIsNoProof: the file changes meanwhile, or the peer is gone.
func TestAReadThatIsNoProof(t *testing.T) {
	const size = 256 << 20
	path := filepath.Join(t.TempDir(), "large")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		time.Sleep(5 * time.Millisecond)
		if err := os.Truncate(path, size+1); err != nil {
			t.Error(err)
		}
	}()
	if _, err := readUnchanged(t.Context(), root, "large"); err == nil {
		t.Error("a file that changed while it was read counts as read")
	}
	<-ended

	gone, cancel := context.WithCancel(t.Context())
	time.AfterFunc(5*time.Millisecond, cancel)
	if _, err := readUnchanged(gone, root, "large"); !errors.Is(err, context.Canceled) {
		t.Errorf("read for a peer that is gone = %v, want it to stop", err)
	}
}
