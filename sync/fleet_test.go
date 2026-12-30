package sync

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// fleet is a hub and the machines that sync one folder with it.
type fleet struct {
	hub  *machine
	node *config.Node
	// intercept answers a machine's call in place of the hub where it returns
	// true.
	intercept func(w http.ResponseWriter, r *http.Request) bool
	server    http.Handler
}

type machine struct {
	fleet *fleet
	store *store.Store
	vol   *config.Volume
}

func newMachine(t *testing.T, f *fleet, name string) *machine {
	t.Helper()
	m := &machine{
		fleet: f,
		store: openStoreWithName(t, filepath.Join(t.TempDir(), name+".db"), name),
		vol: &config.Volume{Name: "pics", Path: t.TempDir(), OffloadRequires: []string{"hub"},
			Ignored: pathselect.Names{".DS_Store"}},
	}
	m.index(t)
	return m
}

func newFleet(t *testing.T) *fleet { return newFleetOf(t, "hub") }

// newFleetOf is a fleet whose hub has another name.
func newFleetOf(t *testing.T, hub string) *fleet {
	t.Helper()
	f := &fleet{}
	f.hub = newMachine(t, f, hub)
	f.hub.vol.Mode = mutable
	f.serve(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.intercept == nil || !f.intercept(w, r) {
			f.server.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.node = &config.Node{Name: hub, Endpoint: endpoint, Token: "test-token"}
	return f
}

// serve starts the hub's agent over the index it has now.
func (f *fleet) serve(t *testing.T) {
	t.Helper()
	srv, err := agent.New(agent.Config{
		Listen: "127.0.0.1:0", Token: "test-token", Version: "test",
		Live: config.NewLive(&config.Config{Volumes: map[string]*config.Volume{"pics": f.hub.vol}}),
	}, f.hub.store)
	if err != nil {
		t.Fatal(err)
	}
	f.server = srv.Handler()
}

func (m *machine) path(rel string) string { return filepath.Join(m.vol.Path, filepath.FromSlash(rel)) }

func (m *machine) index(t *testing.T) {
	t.Helper()
	if _, err := index.Index(context.Background(), m.store, m.vol.Path, index.Options{Name: "pics", Ignored: m.vol.Ignored}); err != nil {
		t.Fatal(err)
	}
}

func (m *machine) write(t *testing.T, rel, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(m.path(rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path(rel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (m *machine) remove(t *testing.T, rel string) {
	t.Helper()
	if err := os.Remove(m.path(rel)); err != nil {
		t.Fatal(err)
	}
}

// adds writes a file and indexes it.
func (m *machine) adds(t *testing.T, rel, body string) {
	t.Helper()
	m.write(t, rel, body)
	m.index(t)
}

func (m *machine) sync(t *testing.T, opts Options) Report {
	t.Helper()
	rep, err := SyncNode(context.Background(), m.store, m.vol, m.fleet.node, opts)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return rep
}

// syncs indexes and syncs, and requires that nothing is left to do.
func (m *machine) syncs(t *testing.T) Report {
	t.Helper()
	m.index(t)
	rep := m.sync(t, Options{})
	if rep.Status != store.RunStatusSuccess || len(rep.Fetch.Left) != 0 {
		t.Fatalf("sync ended %q (%s), left %v", rep.Status, rep.WhyPartial(), rep.Fetch.Left)
	}
	return rep
}

// files is the content of every file in the folder, squirrel's own marker aside.
func (m *machine) files(t *testing.T) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(m.vol.Path, func(abs string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(m.vol.Path, abs)
		if err != nil || strings.HasPrefix(rel, ".squirrel-volume") {
			return err
		}
		body, err := os.ReadFile(abs)
		got[filepath.ToSlash(rel)] = string(body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// visible is files without what lies in the reserved folders.
func (m *machine) visible(t *testing.T) map[string]string {
	t.Helper()
	got := m.files(t)
	maps.DeleteFunc(got, func(rel, _ string) bool { return isReservedSyncPath(rel) })
	return got
}

// requireFiles requires that the folder holds these files and no other, besides
// squirrel's own.
func (m *machine) requireFiles(t *testing.T, want map[string]string) {
	t.Helper()
	if got := m.files(t); !maps.Equal(got, want) {
		t.Fatalf("the folder holds %q, want %q", got, want)
	}
}

func (m *machine) volumeID(t *testing.T) int64 {
	t.Helper()
	v, err := m.store.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	return v.ID
}

// rows is every row of the index, by table.
func (m *machine) rows(t *testing.T) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+m.store.Path()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	out := map[string][]string{}
	for _, table := range textRows(t, db, `SELECT name FROM sqlite_master WHERE type = 'table'`) {
		out[table] = textRows(t, db, `SELECT * FROM "`+table+`"`)
	}
	return out
}

func textRows(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		values, into := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimSuffix(fmt.Sprintln(values...), "\n"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var outcomes = map[offload.Outcome]string{
	offload.OutcomeOffloaded: "offloaded", offload.OutcomeNotDurable: "kept",
	offload.OutcomeDrift: "drift", offload.OutcomeError: "error",
}

// offloads asks to free each path against the hub's word and returns, by path,
// what came of it.
func (m *machine) offloads(t *testing.T, dryRun bool, paths ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, rel := range paths {
		rep, err := offload.Offload(context.Background(), m.store, m.vol.Path, offload.Options{
			Name: "pics", Paths: []string{rel}, Require: m.vol.OffloadRequires, DryRun: dryRun,
			Machines: map[string]offload.AskHeld{"hub": HeldAsker(m.fleet.node)},
		})
		switch {
		case err != nil:
			out[rel] = err.Error()
		case len(rep.Results) != 1:
			out[rel] = fmt.Sprintf("%d results", len(rep.Results))
		default:
			res := rep.Results[0]
			out[rel] = outcomes[res.Outcome]
			for _, f := range res.Failures {
				out[rel] += " " + string(f.Kind)
			}
		}
	}
	return out
}

func (m *machine) lastRun(t *testing.T, received bool) store.Run {
	t.Helper()
	runs, err := m.store.ListRuns(context.Background(), store.ListRunsOpts{Descending: true})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(runs, func(r store.Run) bool {
		return r.Kind == store.RunKindSync && r.PeerNodeID.Valid && !r.Shallow.Valid == received
	})
	if i < 0 {
		t.Fatal("no such sync")
	}
	return runs[i]
}
