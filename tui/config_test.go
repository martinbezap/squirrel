package tui

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/status"
)

// window is a dashboard watching a config file in dir, as `squirrel tui` opens
// it.
type window struct {
	*dashboardModel
	t   *testing.T
	dir string
}

func openWindow(t *testing.T, body string) window {
	t.Helper()
	w := window{t: t, dir: t.TempDir()}
	path := filepath.Join(w.dir, "config.toml")
	w.dashboardModel = newDashboardModel(openTestStore(t), nil)
	w.configPath = path
	if body != "" {
		w.save(body)
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		w.cfg = cfg
	}
	return w
}

func (w window) save(body string) {
	w.t.Helper()
	if err := os.WriteFile(w.configPath, []byte(body), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// refresh does what one refresh of the window does, the probe and the count
// after the fetch.
func (w window) refresh() string {
	w.t.Helper()
	w.readConfig()
	w.Update(w.probeAgent()())
	if count := w.countFiles(); count != nil {
		w.Update(count())
	}
	w.Update(w.fetchData()())
	return w.View()
}

func TestDashboardReadsAddedFolderAtRefresh(t *testing.T) {
	ctx := context.Background()
	pics, docs := t.TempDir(), t.TempDir()
	one := fmt.Sprintf("[volumes.pics]\npath = %q\n", pics)
	two := one + fmt.Sprintf("[destinations.usb]\ntype = \"local\"\nformat = \"mirror\"\nroot = %q\n"+
		"[volumes.docs]\npath = %q\nsync_to = [\"usb\"]\nsync_every = \"1h\"\n", t.TempDir(), docs)
	w := openWindow(t, one)
	if _, err := index.Index(ctx, w.store, docs, index.Options{Name: "docs"}); err != nil {
		t.Fatal(err)
	}
	w.refresh()
	first := w.cfg
	w.refresh()
	if w.cfg != first {
		t.Fatal("an unchanged file was loaded again")
	}

	w.save(two)
	w.refresh()
	want, err := status.Build(ctx, w.store, w.cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := w.data.coverage
	if len(got.Volumes) != 2 || got.Volumes[0].Name != "docs" || got.Level() != want.Level() {
		t.Fatalf("window shows %d volumes at level %v, status has %d at %v",
			len(got.Volumes), got.Level(), len(want.Volumes), want.Level())
	}

	w.save(two + "[volumes.x")
	view := w.refresh()
	if !strings.Contains(view, "showing the last config that loaded") || len(w.data.coverage.Volumes) != 2 {
		t.Fatalf("broken file: want the last config and a line that says so:\n%s", view)
	}
	if line := w.renderConfigError(); strings.Contains(line, "\n") {
		t.Fatalf("the line spans several: %q", line)
	}

	w.save(one)
	if view := w.refresh(); w.configErr != nil || len(w.data.coverage.Volumes) != 1 {
		t.Fatalf("repaired file: %v\n%s", w.configErr, view)
	}
}

func TestDashboardFindsConfigCreatedWhileOpen(t *testing.T) {
	w := openWindow(t, "")
	if view := w.refresh(); strings.Contains(view, "does not load") {
		t.Fatalf("no config file is no error:\n%s", view)
	}
	w.save(fmt.Sprintf("[volumes.pics]\npath = %q\n", t.TempDir()))
	w.refresh()
	if len(w.data.coverage.Volumes) != 1 {
		t.Fatalf("volumes = %d, want the one of the new file", len(w.data.coverage.Volumes))
	}
	if err := os.Remove(w.configPath); err != nil {
		t.Fatal(err)
	}
	if view := w.refresh(); !strings.Contains(view, "showing the last config that loaded") {
		t.Fatalf("removed file:\n%s", view)
	}
}

// TestDashboardDropsCountOfAnEarlierConfig: a count that was under way when the
// file changed belongs to the settings before.
func TestDashboardDropsCountOfAnEarlierConfig(t *testing.T) {
	w := openWindow(t, fmt.Sprintf("[volumes.pics]\npath = %q\n", t.TempDir()))
	late := w.countFiles()
	w.save(fmt.Sprintf("[volumes.docs]\npath = %q\n", t.TempDir()))
	w.readConfig()
	w.Update(late())
	if !w.countedAt.IsZero() || !w.recount {
		t.Fatalf("countedAt %v recount %v, want the late count dropped and another one due", w.countedAt, w.recount)
	}
}

// tlsAgent serves /v1/health on a free port with a certificate of its own.
func tlsAgent(t *testing.T) (addr, certFile string) {
	t.Helper()
	cert, err := agent.GenerateSelfSignedCert("hub")
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(cert.CertPEM, cert.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	certFile = filepath.Join(t.TempDir(), "cert.pem")
	if err := os.WriteFile(certFile, cert.CertPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler:   http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}},
	}
	go func() {
		if err := server.ServeTLS(listener, "", ""); !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { _ = server.Close() })
	return listener.Addr().String(), certFile
}

func agentBody(listen, certFile string) string {
	return fmt.Sprintf("[agent]\nlisten = %q\n[agent.auth]\ntoken = \"tok\"\n[agent.tls]\ncert = %q\nkey = \"unread\"\n", listen, certFile)
}

func TestDashboardAcceptsOnlyTheNamedCertificate(t *testing.T) {
	addr, certFile := tlsAgent(t)
	otherAddr, otherCertFile := tlsAgent(t)
	w := openWindow(t, agentBody(addr, certFile))
	for _, tc := range []struct {
		name, body string
		up         bool
	}{
		{"its own certificate", agentBody(addr, certFile), true},
		{"another certificate in the file", agentBody(addr, otherCertFile), false},
		{"another port with the same certificate", agentBody(otherAddr, certFile), false},
		{"port and certificate changed", agentBody(otherAddr, otherCertFile), true},
		{"no certificate file", agentBody(addr, certFile+".gone"), false},
	} {
		w.save(tc.body)
		view := w.refresh()
		if up := w.agentStatus.err == nil; up != tc.up || !strings.Contains(view, w.agentStatus.url) {
			t.Errorf("%s: up = %v (%v), want %v:\n%s", tc.name, up, w.agentStatus.err, tc.up, view)
		}
	}
}

func TestDashboardAgentWithoutPort(t *testing.T) {
	w := openWindow(t, "[agent]\n")
	if view := w.refresh(); !strings.Contains(view, "no port to ask") {
		t.Errorf("agent without listen:\n%s", view)
	}
	w.save("")
	if view := w.refresh(); !strings.Contains(view, "no [agent] in config") {
		t.Errorf("config without [agent]:\n%s", view)
	}
}
