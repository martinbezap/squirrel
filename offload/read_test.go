package offload

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// question is what a machine was asked about files, the probe folders aside.
type question struct {
	files int
	read  bool
}

// answering is a machine that notes each question, takes takes(read) on the fake
// clock to answer, and has every file until gone says otherwise.
func answering(asked *[]question, passes func(time.Duration), takes func(read bool) time.Duration, gone func(read bool) bool) AskHeld {
	return func(_ context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
		answers := make([]syncproto.HeldAnswer, len(req.Files))
		q := question{read: req.Read}
		for i, f := range req.Files {
			if strings.HasPrefix(filepath.Base(f.Path), ".squirrel-probe-") {
				continue
			}
			q.files++
			answers[i].Held = !gone(req.Read)
		}
		*asked = append(*asked, q)
		passes(takes(req.Read))
		return answers, nil
	}
}

func never(bool) bool { return false }

// reading is a machine's time to answer: long to read, none to look.
func reading(long time.Duration) func(bool) time.Duration {
	return func(read bool) time.Duration {
		if read {
			return long
		}
		return 0
	}
}

func TestOffloadHasTheMachineReadEachFile(t *testing.T) {
	for name, c := range map[string]struct {
		dryRun bool
		long   time.Duration
		want   []question
	}{
		"a read within the minute is the only question": {false, time.Second, []question{{2, true}}},
		"a long read is followed by a look":             {false, time.Hour, []question{{2, true}, {2, false}}},
		"a dry run reads nothing":                       {true, time.Hour, []question{{2, false}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, root := pushedToT1(t, "a", "b")
			var asked []question
			opts := requireT1(map[string]AskHeld{"t1": answering(&asked, fakeClock(t, 0), reading(c.long), never)})
			opts.DryRun = c.dryRun

			rep, err := Offload(context.Background(), s, root, opts)
			if err != nil || rep.Offloaded != 2 || !slices.Equal(asked, c.want) {
				t.Fatalf("offloaded %d, %v, asked %v, want 2 files and %v", rep.Offloaded, err, asked, c.want)
			}
		})
	}
}

// TestOffloadKeepsWhatIsGoneAfterALongRead: what the machine said while reading
// is an hour old, so it is asked again before anything goes.
func TestOffloadKeepsWhatIsGoneAfterALongRead(t *testing.T) {
	s, root := pushedToT1(t, "a")
	var asked []question
	gone := func(read bool) bool { return !read }
	opts := requireT1(map[string]AskHeld{"t1": answering(&asked, fakeClock(t, 0), reading(time.Hour), gone)})

	rep, err := Offload(context.Background(), s, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	oneFailure(t, oneResult(t, rep, "a", OutcomeNotDurable), "t1", FailureNotHeld)
	mustExist(t, filepath.Join(root, "a"))
}

// TestOffloadReadsAgainBeforeAnUnlinkOnceTheAnswerIsOld: more than a minute
// passes while the first file goes, so the answer about the second is old.
func TestOffloadReadsAgainBeforeAnUnlinkOnceTheAnswerIsOld(t *testing.T) {
	s, root := pushedToT1(t, "a", "b")
	var asked []question
	passes := fakeClock(t, 0)
	heldBeforeUnlink(t, func() { passes(2 * time.Minute) })
	opts := requireT1(map[string]AskHeld{"t1": answering(&asked, passes, reading(0), never)})

	rep, err := Offload(context.Background(), s, root, opts)
	want := []question{{2, true}, {1, true}}
	if err != nil || rep.Offloaded != 1 || !slices.Equal(asked, want) {
		t.Fatalf("offloaded %d, %v, asked %v, want the second file and %v", rep.Offloaded, err, asked, want)
	}
}

// TestOffloadTellsAReadThatDidNotFinishFromAHubThatCantBeReached: a connection
// that times out is a context.DeadlineExceeded too.
func TestOffloadTellsAReadThatDidNotFinishFromAHubThatCantBeReached(t *testing.T) {
	for want, answer := range map[string]error{
		"did not finish reading in time": fmt.Errorf("%w: post", syncproto.ErrReadNotFinished),
		"can't be reached":               &url.Error{Op: "Post", URL: "https://hub", Err: context.DeadlineExceeded},
	} {
		s, root := pushedToT1(t, "a")
		opts := requireT1(map[string]AskHeld{"t1": func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
			return nil, answer
		}})

		rep, err := Offload(context.Background(), s, root, opts)
		if err != nil {
			t.Fatal(err)
		}
		failures := oneResult(t, rep, "a", OutcomeNotDurable).Failures
		if len(failures) != 1 || !strings.Contains(failures[0].Summary, want) {
			t.Errorf("failures = %+v, want %q", failures, want)
		}
		mustExist(t, filepath.Join(root, "a"))
	}
}

func TestGroupsAreLimitedByNumberAndSize(t *testing.T) {
	batchesOf(t, 3)
	was := heldBatchBytes
	heldBatchBytes = 10
	t.Cleanup(func() { heldBatchBytes = was })

	var rows []store.FileRow
	for _, size := range []int64{1, 1, 1, 1, 6, 5, 40, 2, 8, 1} {
		rows = append(rows, store.FileRow{SizeBytes: size})
	}
	var got []string
	for _, group := range groups(rows) {
		var sizes []int64
		for _, row := range group {
			sizes = append(sizes, row.SizeBytes)
		}
		got = append(got, fmt.Sprint(sizes))
	}
	if want := []string{"[1 1 1]", "[1 6]", "[5]", "[40]", "[2 8]", "[1]"}; !slices.Equal(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}
}
