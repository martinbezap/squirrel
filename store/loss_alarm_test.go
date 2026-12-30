package store

import (
	"context"
	"testing"
)

type lossFixture struct {
	s      *Store
	volume int64
}

func newLossFixture(t *testing.T) lossFixture {
	t.Helper()
	s := openTestStore(t)
	return lossFixture{s: s, volume: makeVolume(t, s, "/photos")}
}

// list records a present file per path, with the content of its fill byte.
func (f lossFixture) list(t *testing.T, files map[string]byte) {
	t.Helper()
	run := makeRun(t, f.s, f.volume)
	for path, fill := range files {
		row := FileRow{VolumeID: f.volume, Path: path, Blake3: digest(fill), SizeBytes: 1,
			Status: StatusPresent, FirstSeenRunID: run, LastSeenRunID: run}
		if err := f.s.Upsert(context.Background(), row, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// lose scans the folder as one in which only the files at keep are left.
func (f lossFixture) lose(t *testing.T, keep ...string) []string {
	t.Helper()
	ctx := context.Background()
	run := makeRun(t, f.s, f.volume)
	for _, path := range keep {
		row, err := f.s.GetByPath(ctx, f.volume, path)
		if err != nil {
			t.Fatal(err)
		}
		row.LastSeenRunID = run
		if err := f.s.ApplyIndexBatch(ctx, run, []IndexBatchEntry{{Kind: BatchOpTouchSeen, Row: row}}); err != nil {
			t.Fatal(err)
		}
	}
	_, lost, err := f.s.MarkLost(ctx, f.volume, run)
	if err != nil {
		t.Fatal(err)
	}
	return lost
}

func (f lossFixture) alarm(t *testing.T) DestinationAlarm {
	t.Helper()
	self, err := f.s.GetSelfNode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a, err := f.s.GetDestinationAlarm(context.Background(), self.Name)
	if err != nil && !IsNotFound(err) {
		t.Fatal(err)
	}
	return a
}

func TestAFileIsLostOnlyWhereItsContentIsAtNoOtherPath(t *testing.T) {
	f := newLossFixture(t)
	f.list(t, map[string]byte{
		"renamed.jpg": 1, "new/name.jpg": 1,
		"gone.jpg": 2, ".squirrel-history/run-1/gone.jpg": 2, "sub/.squirrel-history/run-1/gone.jpg": 2,
	})

	lost := f.lose(t, "new/name.jpg", ".squirrel-history/run-1/gone.jpg", "sub/.squirrel-history/run-1/gone.jpg")

	if len(lost) != 1 || lost[0] != "gone.jpg" {
		t.Errorf("lost = %q, want gone.jpg alone", lost)
	}
	a := f.alarm(t)
	want := "gone from this disk without `squirrel delete`: \"photos/gone.jpg\""
	if a.Kind != AlarmKindFilesLost || a.Detail != want {
		t.Errorf("alarm = %+v, want %s of %q", a, AlarmKindFilesLost, want)
	}
}

func TestAFolderWithoutALossHasNoAlarm(t *testing.T) {
	f := newLossFixture(t)
	f.list(t, map[string]byte{"a.jpg": 1, "b.jpg": 1})

	if lost := f.lose(t, "a.jpg"); len(lost) != 0 || f.alarm(t).Kind != "" {
		t.Errorf("lost = %q with the alarm %+v, want neither", lost, f.alarm(t))
	}
}

func TestLaterLossesAddToTheStandingAlarm(t *testing.T) {
	f := newLossFixture(t)
	f.list(t, map[string]byte{"a.jpg": 1, "b.jpg": 2, "c.jpg": 3, "d.jpg": 4})
	f.lose(t, "b.jpg", "c.jpg", "d.jpg")
	first := f.alarm(t)

	f.lose(t, "d.jpg")
	f.lose(t)

	a := f.alarm(t)
	if want := first.Detail + " and 3 more"; a.Detail != want {
		t.Errorf("detail = %q, want %q", a.Detail, want)
	}
	if a.RaisedAtNs != first.RaisedAtNs || a.RaisedRunID != first.RaisedRunID {
		t.Errorf("alarm = %+v, want the time and run of %+v", a, first)
	}
}

func TestOnlyAPersonEndsTheAlarmAboutLostFiles(t *testing.T) {
	ctx := context.Background()
	f := newLossFixture(t)
	f.list(t, map[string]byte{"a.jpg": 1})
	f.lose(t)
	name := f.alarm(t).Destination

	cleared, err := f.s.ClearDestinationAlarm(ctx, name, makeRun(t, f.s, f.volume))
	if err != nil || cleared {
		t.Fatalf("a clean verify cleared it: %v, %v", cleared, err)
	}
	if _, err := f.s.AcknowledgeDestinationAlarm(ctx, name, "operator", 0); err != nil {
		t.Fatal(err)
	}
	if a := f.alarm(t); a.Kind != "" {
		t.Errorf("alarm = %+v after it was acknowledged", a)
	}
}

func TestAnOffloadedFileIsNoLoss(t *testing.T) {
	ctx := context.Background()
	f := newLossFixture(t)
	f.list(t, map[string]byte{"a.jpg": 1})
	row, err := f.s.GetByPath(ctx, f.volume, "a.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.MarkOffloaded(ctx, f.volume, "a.jpg", row.ContentID, makeRun(t, f.s, f.volume)); err != nil {
		t.Fatal(err)
	}

	if lost := f.lose(t); len(lost) != 0 || f.alarm(t).Kind != "" {
		t.Errorf("lost = %q with the alarm %+v, want neither", lost, f.alarm(t))
	}
}
