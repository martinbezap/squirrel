package sync

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

func (f *syncFixture) machine(name string) Pair {
	return Pair{Volume: f.vol, Node: &config.Node{Name: name, Endpoint: &url.URL{Scheme: "https", Host: "hub.invalid"}}}
}

func (f *syncFixture) volumeRow(t *testing.T, path string) store.Volume {
	t.Helper()
	v, err := f.store.CreateVolume(context.Background(), f.vol.Name, path)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	return v
}

func allRuns(t *testing.T, s *store.Store) []store.Run {
	t.Helper()
	runs, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	return runs
}

// A push that can't start is recorded as one refused run of its target, so that
// status shows it and the agent counts it for its interval.
func TestRunPairRecordsAPushThatCannotStart(t *testing.T) {
	cases := []struct {
		name    string
		pair    func(t *testing.T, f *syncFixture) Pair
		because string
	}{
		{"no successful index run", func(t *testing.T, f *syncFixture) Pair {
			f.volumeRow(t, f.vol.Path)
			return Pair{Volume: f.vol, Destination: f.dest}
		}, "no successful index run"},
		{"the volume is at another path", func(t *testing.T, f *syncFixture) Pair {
			f.volumeRow(t, t.TempDir())
			return f.machine("hub")
		}, "resolve the conflict"},
		{"no kopia wrapper", func(t *testing.T, f *syncFixture) Pair {
			f.runIndex(t)
			return Pair{Volume: f.vol, Destination: &config.Destination{Name: "repo", Type: "kopia"}}
		}, "kopia wrapper is required"},
		{"a machine under this machine's own name", func(t *testing.T, f *syncFixture) Pair {
			f.runIndex(t)
			self, err := f.store.GetSelfNode(context.Background())
			if err != nil {
				t.Fatalf("GetSelfNode: %v", err)
			}
			return f.machine(self.Name)
		}, "this machine's own"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupFixture(t)
			p := tc.pair(t, f)
			ctx := context.Background()
			before := len(allRuns(t, f.store))

			rep, err := RunPair(ctx, f.store, nil, p, Options{})
			if err == nil || !strings.Contains(err.Error(), tc.because) {
				t.Fatalf("RunPair = %v, want an error that says %q", err, tc.because)
			}
			if got := len(allRuns(t, f.store)) - before; got != 1 {
				t.Fatalf("%d runs recorded, want 1", got)
			}
			v, err := f.store.GetVolumeByName(ctx, f.vol.Name)
			if err != nil {
				t.Fatalf("GetVolumeByName: %v", err)
			}
			last, err := f.store.LatestFinishedPush(ctx, v.ID, p.TargetName(), store.PushKindFor(!p.IsNode()))
			if err != nil {
				t.Fatalf("LatestFinishedPush: %v", err)
			}
			if last.ID != rep.RunID || last.Status != store.RunStatusRefused || rep.Status != store.RunStatusRefused ||
				!strings.Contains(last.Error.String, tc.because) {
				t.Errorf("run = %+v, report run %d status %q; want one refused run that says %q", last, rep.RunID, rep.Status, tc.because)
			}
		})
	}
}

// A push that the next tick should try again, a preview, and a push of a volume
// the index holds no row for record no run.
func TestRunPairRecordsNothingForSomeFailedStarts(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	running := func(kind, destination string) func(*testing.T, *syncFixture) {
		return func(t *testing.T, f *syncFixture) {
			f.runIndex(t)
			v, err := f.store.GetVolumeByName(context.Background(), f.vol.Name)
			if err != nil {
				t.Fatalf("GetVolumeByName: %v", err)
			}
			if kind == store.RunKindIndex {
				_, err = f.store.BeginIndexRun(context.Background(), kind, v.ID, true)
			} else {
				_, err = f.store.BeginRun(context.Background(), kind, v.ID, destination)
			}
			if err != nil {
				t.Fatalf("begin %s run: %v", kind, err)
			}
		}
	}
	unindexed := func(t *testing.T, f *syncFixture) { f.volumeRow(t, f.vol.Path) }
	cases := []struct {
		name    string
		arrange func(t *testing.T, f *syncFixture)
		ctx     context.Context
		opts    Options
		machine bool
	}{
		{name: "a preview", arrange: unindexed, opts: Options{DryRun: true}},
		{name: "a volume never indexed", arrange: func(*testing.T, *syncFixture) {}},
		{name: "a sync in flight", arrange: running(store.RunKindSync, "scratch")},
		{name: "a sync to the machine in flight", arrange: running(store.RunKindSync, "hub"), machine: true},
		{name: "an index in flight", arrange: running(store.RunKindIndex, "")},
		{name: "the agent stops", arrange: unindexed, ctx: cancelled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupFixture(t)
			tc.arrange(t, f)
			p := Pair{Volume: f.vol, Destination: f.dest}
			if tc.machine {
				p = f.machine("hub")
			}
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			before := len(allRuns(t, f.store))

			_, err := RunPair(ctx, f.store, nil, p, tc.opts)
			if err == nil || strings.Contains(err.Error(), "also failed") {
				t.Fatalf("RunPair = %v, want the reason alone", err)
			}
			if got := len(allRuns(t, f.store)) - before; got != 0 {
				t.Errorf("%d runs recorded, want none", got)
			}
		})
	}
}

// A refused run of a push that couldn't start leaves what offload and the next
// push read, the successful pushes, as it was.
func TestAPushThatCannotStartLeavesTheSuccessfulOnes(t *testing.T) {
	f := setupFixture(t)
	writeSpoiled(t, f.vol.Path+"/a.txt", []byte("alpha"))
	f.runIndex(t)
	ctx := context.Background()
	good, err := f.sync(Options{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	moved := *f.vol
	moved.Path = t.TempDir()
	if _, err := RunPair(ctx, f.store, nil, Pair{Volume: &moved, Destination: f.dest}, Options{}); err == nil {
		t.Fatal("a push of the moved volume started")
	}

	v, err := f.store.GetVolumeByName(ctx, f.vol.Name)
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	last, err := f.store.LatestSuccessfulSyncRun(ctx, v.ID, f.dest.Name, store.PushToDestination)
	if err != nil || last.ID != good.RunID {
		t.Errorf("latest successful push = %d, %v; want %d", last.ID, err, good.RunID)
	}
	whole, err := f.store.LastSuccessfulWholeVolumePushRunID(ctx, v.ID, f.dest.Name, store.PushToDestination)
	if err != nil || whole != good.RunID {
		t.Errorf("latest whole-volume push = %d, %v; want %d", whole, err, good.RunID)
	}
}
