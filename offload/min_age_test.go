package offload

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
)

const week = 7 * 24 * time.Hour

// agedVolume indexes one file per age in a new folder and records that t1
// holds them all.
func agedVolume(t *testing.T, ages map[string]time.Duration) (run func(Options) Report, root string) {
	t.Helper()
	s, root := setupStore(t), t.TempDir()
	for name, age := range ages {
		path := filepath.Join(root, name)
		writeFile(t, path, "content of "+name)
		changed := time.Now().Add(-age)
		if err := os.Chtimes(path, changed, changed); err != nil {
			t.Fatalf("set the time of %s: %v", name, err)
		}
	}
	indexVolume(t, s, root)
	v := testVolume(t, s)
	rows, err := s.LoadVolumeIndex(context.Background(), v.ID)
	if err != nil {
		t.Fatal(err)
	}
	var latest int64
	for _, row := range rows {
		latest = max(latest, row.FirstSeenRunID)
	}
	seedVector(t, s, v.ID, "t1", selfNode(t, s).ID, latest)
	return func(opts Options) Report {
		t.Helper()
		opts.Name, opts.Require, opts.Machines = volName, []string{"t1"}, holdsAll("t1")
		rep, err := Offload(context.Background(), s, root, opts)
		if err != nil {
			t.Fatalf("Offload: %v", err)
		}
		return rep
	}, root
}

func freed(rep Report) []string {
	var paths []string
	for _, r := range rep.Results {
		if r.Outcome == OutcomeOffloaded {
			paths = append(paths, r.Path)
		}
	}
	return paths
}

func TestOffloadMinAge(t *testing.T) {
	ages := map[string]time.Duration{
		"future":     -time.Hour,
		"two-hours":  2 * time.Hour,
		"inside":     week - time.Minute,
		"outside":    week + time.Minute,
		"eight-days": 8 * 24 * time.Hour,
	}
	all := []string{"eight-days", "future", "inside", "outside", "two-hours"}
	whole := []string{"."}
	cases := []struct {
		name        string
		opts        Options
		freed, left []string
	}{
		{"the setting", Options{Paths: whole, MinAge: week},
			[]string{"eight-days", "outside"}, []string{"future", "inside", "two-hours"}},
		{"zero takes any age", Options{Paths: whole}, all, nil},
		{"another time", Options{Paths: whole, MinAge: time.Hour},
			[]string{"eight-days", "inside", "outside", "two-hours"}, []string{"future"}},
		{"a shorter --older-than counts", Options{Paths: whole, MinAge: week, OlderThan: time.Hour},
			[]string{"eight-days", "inside", "outside", "two-hours"}, nil},
		{"a longer --older-than counts", Options{Paths: whole, MinAge: time.Hour, OlderThan: week + time.Hour},
			[]string{"eight-days"}, nil},
		{"a named file is no exception", Options{Paths: []string{"two-hours"}, MinAge: week},
			nil, []string{"two-hours"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run, root := agedVolume(t, ages)
			rep := run(c.opts)
			if got := freed(rep); !slices.Equal(got, c.freed) {
				t.Errorf("freed %v, want %v", got, c.freed)
			}
			if !slices.Equal(rep.TooNew, c.left) || len(rep.SelectorMisses) > 0 {
				t.Errorf("left for age %v, want %v; misses %v", rep.TooNew, c.left, rep.SelectorMisses)
			}
			for _, name := range all {
				if slices.Contains(c.freed, name) {
					mustBeGone(t, filepath.Join(root, name))
				} else {
					mustExist(t, filepath.Join(root, name))
				}
			}
		})
	}
}

func TestOffloadMinAgeLeavesTheOtherRefusals(t *testing.T) {
	run, root := agedVolume(t, map[string]time.Duration{"changed": 2 * week})
	writeFile(t, filepath.Join(root, "changed"), "saved since the index run")
	rep := run(Options{Paths: []string{"."}, MinAge: week})
	oneResult(t, rep, "changed", OutcomeDrift)
	mustExist(t, filepath.Join(root, "changed"))
}

func TestReadinessCountsOnlyWhatIsOldEnough(t *testing.T) {
	s, root := setupStore(t), t.TempDir()
	writeFile(t, filepath.Join(root, "new"), "new")
	writeFile(t, filepath.Join(root, "old"), "older")
	changed := time.Now().Add(-2 * week)
	if err := os.Chtimes(filepath.Join(root, "old"), changed, changed); err != nil {
		t.Fatal(err)
	}
	indexVolume(t, s, root)
	v := testVolume(t, s)
	seedVector(t, s, v.ID, "t1", selfNode(t, s).ID, rowAt(t, s, v.ID, "new").FirstSeenRunID)

	rep, err := Readiness(context.Background(), s, ReadinessOptions{VolumeID: v.ID, Require: []string{"t1"}, Nodes: map[string]*config.Node{"t1": {}}, MinAge: week})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OffloadableFiles != 1 || rep.OffloadableBytes != 5 || rep.PresentFiles != 2 || rep.RefusedFiles["t1"] != 0 {
		t.Errorf("readiness = %+v, want the old file of two offloadable and none refused", rep)
	}
}
