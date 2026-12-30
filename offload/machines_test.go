package offload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// pushedToT1 indexes the files and records a verified push of them to the
// machine t1.
func pushedToT1(t *testing.T, files ...string) (*store.Store, string) {
	t.Helper()
	root := t.TempDir()
	for _, f := range files {
		writeFile(t, filepath.Join(root, f), "content of "+f)
	}
	s := setupStore(t)
	idx := indexVolume(t, s, root)
	seedVector(t, s, testVolume(t, s).ID, "t1", selfNode(t, s).ID, idx.RunID)
	return s, root
}

func batchesOf(t *testing.T, files int) {
	t.Helper()
	was := heldBatchFiles
	heldBatchFiles = files
	t.Cleanup(func() { heldBatchFiles = was })
}

func requireT1(machines map[string]AskHeld) Options {
	return Options{Name: volName, Paths: []string{"."}, Require: []string{"t1"}, Machines: machines}
}

// TestNameDeclaredNowhereRefusesTheWholeOffload: a required name that is neither
// a destination nor a node refuses before a run opens and before a machine is
// asked, whatever the records hold.
func TestNameDeclaredNowhereRefusesTheWholeOffload(t *testing.T) {
	s, root := pushedToT1(t, "a.txt")
	recordDestinationPush(t, s, testVolume(t, s).ID, "usb")
	asked := func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
		t.Error("a machine was asked")
		return nil, errors.New("asked")
	}
	cases := map[string]Options{
		"fresh proof":                {},
		"proof older than the limit": {MaxEvidenceAge: time.Nanosecond},
		"dry run":                    {DryRun: true},
	}
	runs := countRuns(t, s)
	for name, opts := range cases {
		opts.Name, opts.Paths, opts.Require = volName, []string{"."}, []string{"t1", "usb"}
		opts.Machines = map[string]AskHeld{"t1": asked}
		rep, err := Offload(context.Background(), s, root, opts)
		want := `offload_requires target "usb" is declared neither as a destination nor as a node, so nothing is freed`
		if err == nil || !strings.Contains(err.Error(), want) || len(rep.Results) != 0 || rep.RunID != 0 {
			t.Errorf("%s: report = %+v, err = %v; want the refusal and no verdict", name, rep, err)
		}
	}
	if got := countRuns(t, s); got != runs {
		t.Errorf("runs = %d, want %d", got, runs)
	}
	mustExist(t, filepath.Join(root, "a.txt"))
}

func TestMachineWithoutAnAnswerIsAskedOnce(t *testing.T) {
	batchesOf(t, 1)
	answers := map[string]AskHeld{
		"error": func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
			return nil, errors.New("disk on fire")
		},
		"too few answers": func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
			return nil, nil
		},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			s, root := pushedToT1(t, "a", "b", "c")
			calls := 0
			rep, err := Offload(context.Background(), s, root, requireT1(map[string]AskHeld{
				"t1": func(ctx context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
					calls++
					return answer(ctx, req)
				},
			}))
			if err != nil || calls != 1 || rep.NotDurable != 3 {
				t.Fatalf("calls = %d, report = %+v, err = %v; want one question and three refusals", calls, rep.Results, err)
			}
			if len(rep.Blocked) != 1 || rep.Blocked[0].Files != 3 {
				t.Errorf("blocked = %+v, want one group of three", rep.Blocked)
			}
			mustExist(t, filepath.Join(root, "a"))
		})
	}
}

// TestBatchIsAskedRightBeforeItsFilesGo: at each question the files of earlier
// batches are gone and those it names are still there.
func TestBatchIsAskedRightBeforeItsFilesGo(t *testing.T) {
	batchesOf(t, 2)
	names := []string{"a", "b", "c", "d", "e"}
	s, root := pushedToT1(t, names...)
	var asked, onDisk []string
	held := holdsAll("t1")["t1"]

	rep, err := Offload(context.Background(), s, root, requireT1(map[string]AskHeld{
		"t1": func(ctx context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
			var batch, left string
			for _, f := range req.Files {
				if !strings.Contains(f.Path, volmark.ProbePrefix) {
					batch += f.Path
				}
			}
			for _, n := range names {
				if _, err := os.Lstat(filepath.Join(root, n)); err == nil {
					left += n
				}
			}
			asked, onDisk = append(asked, batch), append(onDisk, left)
			return held(ctx, req)
		},
	}))
	if err != nil || rep.Offloaded != len(names) {
		t.Fatalf("report = %+v, err = %v", rep.Results, err)
	}
	if !slices.Equal(asked, []string{"ab", "cd", "e"}) || !slices.Equal(onDisk, []string{"abcde", "cde", "e"}) {
		t.Errorf("asked %v with %v on disk", asked, onDisk)
	}
}

// TestOnlyMachinesAreAsked: a destination is judged by its records. A machine is
// asked about the files its own records pass, also one that a destination
// refuses, so that the report never counts it for a file it was not asked about.
func TestOnlyMachinesAreAsked(t *testing.T) {
	s, root := pushedToT1(t, "a.txt")
	writeFile(t, filepath.Join(root, "new.txt"), "added after the push")
	indexVolume(t, s, root)
	var asked []syncproto.HeldFile
	rep, err := Offload(context.Background(), s, root, Options{
		Name: volName, Paths: []string{"."}, Require: []string{"t1", "usb"}, RequireDests: destinationsNamed("usb"), Looks: asRecorded("usb"),
		Machines: map[string]AskHeld{
			"usb": func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
				t.Error("a destination was asked")
				return nil, nil
			},
			"t1": func(_ context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
				asked = append(asked, req.Files...)
				return []syncproto.HeldAnswer{{Why: "gone"}, {}}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || asked[0].Path != "a.txt" || !strings.HasPrefix(asked[1].Path, volmark.ProbePrefix) {
		t.Errorf("t1 was asked about %+v, want only the file its records pass", asked)
	}
	var refused []string
	for _, f := range oneResult(t, rep, "a.txt", OutcomeNotDurable).Failures {
		refused = append(refused, f.Target+" "+string(f.Kind))
	}
	slices.Sort(refused)
	if want := []string{"t1 not-held", "usb not-pushed"}; !slices.Equal(refused, want) {
		t.Errorf("refusals = %v, want %v", refused, want)
	}
}

// TestCancelledQuestionStopsTheRun: a cancelled command is no verdict on the
// machine, and its run is finalised.
func TestCancelledQuestionStopsTheRun(t *testing.T) {
	s, root := pushedToT1(t, "a.txt")
	ctx, cancel := context.WithCancel(context.Background())

	rep, err := Offload(ctx, s, root, requireT1(map[string]AskHeld{
		"t1": func(ctx context.Context, _ syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
			cancel()
			return nil, ctx.Err()
		},
	}))
	if !errors.Is(err, context.Canceled) || len(rep.Results) != 0 {
		t.Fatalf("report = %+v, err = %v; want the cancellation and no verdict", rep.Results, err)
	}
	run, err := s.GetRun(context.Background(), rep.RunID)
	if err != nil || run.Status != store.RunStatusFailed || rep.FinishErr != nil {
		t.Errorf("run = %+v (%v, %v), want it failed", run.Status, err, rep.FinishErr)
	}
	mustExist(t, filepath.Join(root, "a.txt"))
}

// TestOffloadKeepsFilesBesideWhichNoEmptyFolderCanBeMade: without it nothing
// shows whether t1 looks at this very folder. Files in other folders go.
func TestOffloadKeepsFilesBesideWhichNoEmptyFolderCanBeMade(t *testing.T) {
	skipIfRoot(t)
	s, root := pushedToT1(t, "a.txt", "ro/b.txt")
	closed := filepath.Join(root, "ro")
	if err := os.Chmod(closed, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })

	rep, err := Offload(context.Background(), s, root, requireT1(holdsAll("t1")))
	if err != nil {
		t.Fatal(err)
	}
	oneResult(t, rep, "a.txt", OutcomeOffloaded)
	kept := oneResult(t, rep, "ro/b.txt", OutcomeNotDurable)
	if len(kept.Failures) != 1 || !strings.Contains(kept.Failures[0].Summary, "this machine can't make an empty folder") {
		t.Errorf("refusals = %+v, want the missing empty folder", kept.Failures)
	}
}

// TestOffloadKeepsFilesOfAFolderKnownByTwoSpellings: on a disk that ignores
// case, both spellings are one folder, and t1 looks at that very folder.
func TestOffloadKeepsFilesOfAFolderKnownByTwoSpellings(t *testing.T) {
	_, root := pushedToT1(t, "0/first.txt", "A/x.txt")
	if _, err := os.Stat(filepath.Join(root, "a")); err != nil {
		t.Skip("the disk tells upper case from lower case")
	}
	a := &asker{gate: &gate{}, volume: volName, dir: openRoot(t, root), silent: map[string]Failure{}, machines: map[string]AskHeld{
		"t1": func(_ context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
			answers := make([]syncproto.HeldAnswer, len(req.Files))
			for i, f := range req.Files {
				if answers[i].Held = !strings.Contains(f.Path, volmark.ProbePrefix); !answers[i].Held && !strings.HasPrefix(f.Path, "0/") {
					answers[i].Why = syncproto.HeldWhyFolder
				}
			}
			return answers, nil
		},
	}}
	out := make([][]Failure, 3)
	if err := a.confirm(context.Background(), "t1", []store.FileRow{{Path: "0/first.txt"}, {Path: "A/x.txt"}, {Path: "a/y.txt"}}, out, true); err != nil {
		t.Fatal(err)
	}
	if len(out[0]) != 0 || len(out[1]) != 1 || len(out[2]) != 1 {
		t.Errorf("refusals = %+v, want one for each file of the folder t1 looks at", out)
	}
}
