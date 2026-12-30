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
// that the destination can't be looked at. probe names the empty folders that
// stand beside the files and in the top of the volume while an sftp destination
// is looked at, and is empty for a local one.
type Look func(ctx context.Context, volume, probe string, files [][]store.Proof) (unseen []error, err error)

// Unlooked is a required target that a trusting offload neither looks at nor
// asks.
type Unlooked struct {
	Target string
	// LastSync is when the last successful sync of the volume to it ended, zero
	// when there is none.
	LastSync time.Time
}

// judgementLimit is how long after a question its answer is acted on.
var judgementLimit = time.Minute

var wallNow = func() time.Time { return time.Now().Round(0) }

// moment is a reading of both clocks an answer is aged by: the wall clock, which
// goes on while a machine sleeps, and the monotonic one, which goes on while the
// wall clock is set back.
type moment struct{ wall, monotonic time.Time }

func present() moment { return moment{wall: wallNow(), monotonic: time.Now()} }

// tooOld reports whether what was asked at m is older than judgementLimit. A
// time ahead of the wall clock has no age and counts as too old.
func (m moment) tooOld() bool {
	age := wallNow().Sub(m.wall)
	return age < 0 || age > judgementLimit || time.Since(m.monotonic) > judgementLimit
}

// verdict is what stands against one file, in answer to a question put at asked.
type verdict struct {
	asked    moment
	failures []Failure
}

// judge asks about rows and returns the verdict on each. Where reading the files
// took longer than an answer lasts, those that passed are asked about once more,
// without the reading.
func (a *asker) judge(ctx context.Context, rows []store.FileRow) ([]verdict, error) {
	asked := present()
	failures, err := a.refusals(ctx, rows, a.reads)
	if err == nil && a.reads && asked.tooOld() {
		asked, err = a.askAgain(ctx, rows, failures)
	}
	if err != nil {
		return nil, err
	}
	out := make([]verdict, len(rows))
	for i := range out {
		out[i] = verdict{asked: asked, failures: failures[i]}
	}
	return out, nil
}

// askAgain asks, without any reading, about the rows that failures has nothing
// against, adds what it hears, and returns when it asked.
func (a *asker) askAgain(ctx context.Context, rows []store.FileRow, failures [][]Failure) (moment, error) {
	var passed []store.FileRow
	var at []int
	for i, row := range rows {
		if len(failures[i]) == 0 {
			passed, at = append(passed, row), append(at, i)
		}
	}
	asked := present()
	again, err := a.refusals(ctx, passed, false)
	if err != nil {
		return asked, err
	}
	for n, i := range at {
		failures[i] = again[n]
	}
	return asked, nil
}

// expired reports whether v rests on answers too old to delete on. A trusting
// offload goes by its records, which have no age here.
func (a *asker) expired(v verdict) bool { return !a.trusting && v.asked.tooOld() }

// renew returns v while it may be acted on, and else asks about row alone. When
// that answer is itself too old once it is there, row stays.
func (a *asker) renew(ctx context.Context, row store.FileRow, v verdict) (verdict, error) {
	if !a.expired(v) {
		return v, nil
	}
	alone, err := a.judge(ctx, []store.FileRow{row})
	if err != nil {
		return verdict{}, err
	}
	v = alone[0]
	if len(v.failures) == 0 && a.expired(v) {
		v.failures = tooSlow(a.gate.require)
	}
	return v, nil
}

// tooSlow is the refusal of every required target when what they said got too
// old to delete on.
func tooSlow(require []string) []Failure {
	out := make([]Failure, len(require))
	for i, target := range require {
		out[i] = Failure{
			Target:  target,
			Kind:    FailureTooSlow,
			Summary: "the answers took too long, so nothing is deleted on them",
			Advice:  "run offload again; a file that the required targets take more than a minute to answer about stays",
			Detail:  fmt.Sprintf("an answer is used for %s after the question, and not once the clock is set back", judgementLimit),
		}
	}
	return out
}

// look looks at the destination target for the rows its records pass, and adds
// its refusal to each of those it shows no counting record of.
func (a *asker) look(ctx context.Context, target string, rows []store.FileRow, out [][]Failure) error {
	probe, remove := a.probesForLook(target, rows, out)
	defer remove()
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
	unseen, silent, err := heard(ctx, a, target, len(files), a.noLookFailure, func() ([]error, error) {
		if a.looks[target] == nil {
			return nil, errors.New("there is no way to look at it")
		}
		return a.looks[target](ctx, a.volume, probe, files)
	})
	if err != nil {
		return err
	}
	for n, i := range asked {
		switch {
		case silent != nil:
			out[i] = append(out[i], *silent)
		case unseen[n] != nil:
			out[i] = append(out[i], notThereFailure(target, a.gate.dests[target].Format, unseen[n]))
		}
	}
	return nil
}

// probesForLook puts the empty folders an sftp destination is searched for:
// beside each file, and in the top of the volume, without which no file counts.
// A local destination needs none.
func (a *asker) probesForLook(target string, rows []store.FileRow, out [][]Failure) (name string, remove func()) {
	if a.gate.dests[target].Type != "sftp" || len(unrefused(target, out)) == 0 {
		return "", func() {}
	}
	p := a.newProbes()
	p.putBeside(target, rows, out)
	if err := p.put("."); err != nil {
		for _, i := range unrefused(target, out) {
			out[i] = append(out[i], noProbeFailure(target, err))
		}
	}
	return p.name, p.remove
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
		if g.lastPush[target].Run == 0 {
			continue
		}
		run, err := g.store.GetRun(ctx, g.lastPush[target].Run)
		if err != nil {
			return nil, fmt.Errorf("look up the last sync to %q: %w", target, err)
		}
		out[i].LastSync = time.Unix(0, run.EndedAtNs.Int64)
	}
	return out, nil
}

func (a *asker) noLookFailure(target string, err error) Failure {
	f := Failure{
		Target:  target,
		Kind:    FailureNoLook,
		Summary: fmt.Sprintf("can't look at %s, so nothing is freed on it", target),
		Advice: fmt.Sprintf("have %[1]s mounted or reachable with its files and markers in place, and run offload again. "+
			"Only if it is the right disk or server with the files still on it, and just a marker is missing, "+
			"`squirrel sync %[2]s --to %[1]s --init` writes it again. If the files are gone for good, "+
			"`squirrel destination reset %[1]s` starts it over and first names what to restore", target, a.volume),
		Detail: err.Error(),
	}
	if errors.Is(err, store.ErrInsideSource) {
		f.Summary = fmt.Sprintf("%s is the folder itself or lies inside it, so it is no second copy and nothing is freed on it", target)
		f.Advice = fmt.Sprintf("give %s a root outside the folder, then run offload again", target)
	}
	return f
}

func notThereFailure(target, format string, unseen error) Failure {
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
	case format == config.FormatEncrypted:
		f.Advice = fmt.Sprintf("run `squirrel verify %s`, which records the loss; then put the missing files back and "+
			"run `squirrel verify %s` again, or start over with `squirrel destination reset %s` — a sync refuses until "+
			"one of the two", target, target, target)
	}
	return f
}
