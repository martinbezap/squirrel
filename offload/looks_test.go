package offload

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// sees is a look that finds the first seen files of all it is ever asked about,
// notes the size of each question in asked, and passes time by perFile for
// each file of it.
func sees(seen int, asked *[]int, passes func(time.Duration), perFile time.Duration) Look {
	return func(_ context.Context, _ string, files [][]store.Proof) ([]error, error) {
		*asked = append(*asked, len(files))
		passes(time.Duration(len(files)) * perFile)
		unseen := make([]error, len(files))
		for i := range unseen {
			if seen <= 0 {
				unseen[i] = store.ErrNotAsRecorded
			}
			seen--
		}
		return unseen, nil
	}
}

// fakeClock replaces the wall clock for the length of the test. Each reading of
// it is step later than the one before, and the function returned passes time.
func fakeClock(t *testing.T, step time.Duration) (passes func(time.Duration)) {
	t.Helper()
	now, was := time.Now(), wallNow
	wallNow = func() time.Time { now = now.Add(step); return now }
	t.Cleanup(func() { wallNow = was })
	return func(d time.Duration) { now = now.Add(d) }
}

func (m mirrored) offload(t *testing.T) Report {
	t.Helper()
	rep, err := Offload(context.Background(), m.s, m.root, m.opts)
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	return rep
}

func TestOffloadLooksOncePerBatch(t *testing.T) {
	batchesOf(t, 2)
	m := newMirrored(t)
	var asked []int
	m.opts.Looks = map[string]Look{"usb": sees(3, &asked, fakeClock(t, 0), 0)}

	rep := m.offload(t)
	if rep.Offloaded != 3 || !slices.Equal(asked, []int{2, 1}) {
		t.Fatalf("offloaded %d with questions about %v files, want 3 and [2 1]", rep.Offloaded, asked)
	}
}

// TestOffloadLooksAgainOnceTheLookIsOld: a machine that slept, or a big file
// being hashed, lets more than a minute pass between the look and the deletion.
func TestOffloadLooksAgainOnceTheLookIsOld(t *testing.T) {
	m := newMirrored(t)
	var asked []int
	m.opts.Looks = map[string]Look{"usb": sees(3, &asked, fakeClock(t, 40*time.Second), 0)}

	rep := m.offload(t)
	if rep.Offloaded != 0 || len(asked) < 2 {
		t.Fatalf("offloaded %d after %d look(s), want none: the second look finds nothing", rep.Offloaded, len(asked))
	}
	for _, name := range []string{"a", "b", "c"} {
		mustExist(t, filepath.Join(m.root, name))
	}
}

// TestOffloadInterruptEndsARepeatedLook: Ctrl-C lands while the look that
// follows a long hash hangs. The file in hand stays and the offload stops.
func TestOffloadInterruptEndsARepeatedLook(t *testing.T) {
	m := newMirrored(t)
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	fakeClock(t, 40*time.Second)
	asked := 0
	m.opts.Looks = map[string]Look{"usb": func(ctx context.Context, _ string, files [][]store.Proof) ([]error, error) {
		if asked++; asked == 1 {
			return make([]error, len(files)), nil
		}
		interrupt()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			t.Error("the interrupt did not reach the look")
			return make([]error, len(files)), nil
		}
	}}

	rep, err := Offload(ctx, m.s, m.root, m.opts)
	if !errors.Is(err, context.Canceled) || rep.Offloaded != 0 {
		t.Fatalf("offloaded %d, err = %v; want none and the interrupt", rep.Offloaded, err)
	}
	for _, name := range []string{"a", "b", "c"} {
		mustExist(t, filepath.Join(m.root, name))
		if got := m.status(t, name); got != store.StatusPresent {
			t.Errorf("%s is %q, want present", name, got)
		}
	}
}

// TestOffloadAsksAboutFewerFilesAfterASlowLook: a look that itself takes more
// than a minute would be old for every file of the batch.
func TestOffloadAsksAboutFewerFilesAfterASlowLook(t *testing.T) {
	m := newMirrored(t)
	var asked []int
	m.opts.Looks = map[string]Look{"usb": sees(99, &asked, fakeClock(t, 0), 40*time.Second)}

	rep := m.offload(t)
	if rep.Offloaded != 3 || !slices.Equal(asked, []int{3, 1, 1, 1}) {
		t.Fatalf("offloaded %d with questions about %v files, want 3 and [3 1 1 1]", rep.Offloaded, asked)
	}
}

func TestOffloadAsksADestinationThatFailedNoMore(t *testing.T) {
	batchesOf(t, 1)
	m := newMirrored(t)
	asked := 0
	m.opts.Looks = map[string]Look{"usb": func(context.Context, string, [][]store.Proof) ([]error, error) {
		asked++
		return nil, errors.New("the disk hangs")
	}}

	rep := m.offload(t)
	if asked != 1 || rep.NotDurable != 3 {
		t.Fatalf("asked %d time(s), %d refused; want 1 and 3", asked, rep.NotDurable)
	}
	for _, result := range rep.Results {
		oneFailure(t, result, "usb", FailureNoLook)
	}
}

func TestOffloadFreesNothingWithoutALook(t *testing.T) {
	m := newMirrored(t)
	m.opts.Looks = nil

	rep := m.offload(t)
	if rep.Offloaded != 0 || rep.NotDurable != 3 {
		t.Fatalf("report = %+v, want every file refused", rep.Results)
	}
	oneFailure(t, oneResult(t, rep, "a", OutcomeNotDurable), "usb", FailureNoLook)
}

func TestTrustingOffloadLooksAtNothing(t *testing.T) {
	m := newMirrored(t)
	m.opts.Looks = map[string]Look{"usb": func(context.Context, string, [][]store.Proof) ([]error, error) {
		t.Error("a destination was looked at")
		return nil, errors.New("looked")
	}}
	var told []Unlooked
	m.opts.TrustLastSync = func(targets []Unlooked) {
		told = targets
		mustExist(t, filepath.Join(m.root, "a"))
	}

	rep := m.offload(t)
	if rep.Offloaded != 3 {
		t.Fatalf("report = %+v, want every file freed", rep.Results)
	}
	if len(told) != 1 || told[0].Target != "usb" || time.Since(told[0].LastSync) > time.Minute {
		t.Errorf("told of %+v, want usb and its sync just now", told)
	}
}

// TestTrustingOffloadAsksNoMachine: the records still have to prove each file,
// so a target without any keeps them.
func TestTrustingOffloadAsksNoMachine(t *testing.T) {
	s, root := pushedToT1(t, "a.txt")
	opts := requireT1(map[string]AskHeld{"t1": func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
		t.Error("a machine was asked")
		return nil, errors.New("asked")
	}})
	var told []Unlooked
	opts.TrustLastSync = func(targets []Unlooked) { told = targets }
	opts.Require, opts.RequireDests, opts.DryRun = []string{"t1", "usb"}, destinationsNamed("usb"), true

	rep, err := Offload(context.Background(), s, root, opts)
	if err != nil {
		t.Fatalf("Offload: %v", err)
	}
	oneFailure(t, oneResult(t, rep, "a.txt", OutcomeNotDurable), "usb", FailureNotPushed)
	if len(told) != 2 || !told[1].LastSync.IsZero() {
		t.Errorf("told of %+v, want both targets, usb never synced", told)
	}
}

// TestLookIsGivenOnlyTheRecordsThatCount: a look holds a file as soon as one of
// the records it gets is there.
func TestLookIsGivenOnlyTheRecordsThatCount(t *testing.T) {
	m := setupMixedRecords(t)
	m.object("two-keys", "sealed", true, "lost")
	m.pack("two-keys", "sealed", "held")
	m.object("withdrawn", "sealed", false, "held")
	dests := destinationsNamed("sealed")
	dests["sealed"].Encrypted = true
	refusal := func(needed []string) (string, string) {
		if needed[0] == "held" {
			return "", ""
		}
		return "needs " + needed[0], "bring it back"
	}
	g, err := loadGate(context.Background(), m.s, m.volume.ID, []string{"sealed"}, dests, refusal, store.NowNs(), 0)
	if err != nil {
		t.Fatal(err)
	}

	proofs, err := g.countingProofs(context.Background(), m.content("two-keys"), "sealed")
	if err != nil || len(proofs) != 1 || !proofs[0].Pack || proofs[0].Size != 1 {
		t.Errorf("two-keys = %+v, %v; want the pack under the held key alone", proofs, err)
	}
	proofs, err = g.countingProofs(context.Background(), m.content("withdrawn"), "sealed")
	if err != nil || len(proofs) != 0 {
		t.Errorf("withdrawn = %+v, %v; want no record", proofs, err)
	}
}
