package offload

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// Look looks at one destination for each file of a batch, given the records of
// its content that count. unseen holds, per file, nil when what one of its
// records says is there, and else what stands in the way:
// store.ErrNotAsRecorded where the destination showed that it isn't. err means
// that the destination can't be looked at.
type Look func(ctx context.Context, volume string, files [][]store.Proof) (unseen []error, err error)

// Unlooked is a required target that a trusting offload neither looks at nor
// asks.
type Unlooked struct {
	Target string
	// LastSync is when the last successful sync of the volume to it ended, zero
	// when there is none.
	LastSync time.Time
}

// judgementLimit is how long what the gate, the destinations and the machines
// said is acted on, by the wall clock, which goes on while a machine sleeps.
var judgementLimit = time.Minute

var wallNow = func() time.Time { return time.Now().Round(0) }

// judgement is what was said last about the files of one batch: the refusals of
// rows[from:from+len(failures)], asked for at the time at.
type judgement struct {
	rows     []store.FileRow
	size     int // how many files the next question covers
	from     int
	at       time.Time
	failures [][]Failure
}

// of returns the refusals of rows[i], asked for no longer than judgementLimit
// ago. A question that itself takes longer is asked again for half as many
// files, down to one.
func (j *judgement) of(ctx context.Context, a *asker, i int) ([]Failure, error) {
	if i-j.from < len(j.failures) && wallNow().Sub(j.at) <= judgementLimit {
		return j.failures[i-j.from], nil
	}
	for {
		size := min(j.size, len(j.rows)-i)
		at := wallNow()
		failures, err := a.refusals(ctx, j.rows[i:i+size])
		if err != nil {
			return nil, err
		}
		if size == 1 || wallNow().Sub(at) <= judgementLimit {
			j.from, j.at, j.failures = i, at, failures
			return failures[0], nil
		}
		j.size = size / 2
	}
}

// look looks at the destination target for the rows its records pass, and adds
// its refusal to each of those it shows no counting record of.
func (a *asker) look(ctx context.Context, target string, rows []store.FileRow, out [][]Failure) error {
	asked := unrefused(target, out)
	if len(asked) == 0 {
		return nil
	}
	files := make([][]store.Proof, len(asked))
	for n, i := range asked {
		var err error
		if files[n], err = a.gate.countingProofs(ctx, rows[i].ContentID, target); err != nil {
			return err
		}
	}
	unseen, silent, err := heard(ctx, a, target, len(files), noLookFailure, func() ([]error, error) {
		if a.looks[target] == nil {
			return nil, errors.New("there is no way to look at it")
		}
		return a.looks[target](ctx, a.volume, files)
	})
	if err != nil {
		return err
	}
	for n, i := range asked {
		switch {
		case silent != nil:
			out[i] = append(out[i], *silent)
		case unseen[n] != nil:
			out[i] = append(out[i], notThereFailure(target, a.gate.dests[target].Layout, unseen[n]))
		}
	}
	return nil
}

// countingProofs returns the records of the content on target that the gate
// counts: the ones a look has to find.
func (g *gate) countingProofs(ctx context.Context, contentID int64, target string) ([]store.Proof, error) {
	proofs, err := g.store.ContentProofs(ctx, contentID, target)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(proofs, func(p store.Proof) bool {
		return !judgeRecords([][]string{p.Keys}, g.encrypted[target], g.keyRefusal).counts
	}), nil
}

// unlooked lists the required targets with their last successful syncs.
func (g *gate) unlooked(ctx context.Context) ([]Unlooked, error) {
	out := make([]Unlooked, len(g.require))
	for i, target := range g.require {
		out[i].Target = target
		if g.lastPush[target] == 0 {
			continue
		}
		run, err := g.store.GetRun(ctx, g.lastPush[target])
		if err != nil {
			return nil, fmt.Errorf("look up the last sync to %q: %w", target, err)
		}
		out[i].LastSync = time.Unix(0, run.EndedAtNs.Int64)
	}
	return out, nil
}

func noLookFailure(target string, err error) Failure {
	f := Failure{
		Target:  target,
		Kind:    FailureNoLook,
		Summary: fmt.Sprintf("can't look at %s, so nothing is freed on it", target),
		Advice: fmt.Sprintf("have %s mounted or reachable with its files and markers in place, and run offload again; "+
			"if they are gone for good, `squirrel destination reset %s` starts it over and first names what to restore", target, target),
		Detail: err.Error(),
	}
	if errors.Is(err, store.ErrInsideSource) {
		f.Summary = fmt.Sprintf("%s is the folder itself or lies inside it, so it is no second copy and nothing is freed on it", target)
		f.Advice = fmt.Sprintf("give %s a root outside the folder, then run offload again", target)
	}
	return f
}

func notThereFailure(target, layout string, unseen error) Failure {
	f := Failure{
		Target:  target,
		Kind:    FailureNotThere,
		Summary: fmt.Sprintf("%s no longer holds this file as this machine recorded it", target),
		Advice:  fmt.Sprintf("run `squirrel verify %s`, after which the next sync sends the file again", target),
		Detail:  unseen.Error(),
	}
	switch {
	case !errors.Is(unseen, store.ErrNotAsRecorded):
		f.Summary = fmt.Sprintf("%s could not show this file, so it stays", target)
		f.Advice = "fix what is reported below and run offload again"
	case layout == config.LayoutPacked:
		f.Advice = fmt.Sprintf("run `squirrel verify %s`, which records the loss; then put the missing files back and "+
			"run `squirrel verify %s` again, or start over with `squirrel destination reset %s` — a sync refuses until "+
			"one of the two", target, target, target)
	}
	return f
}
