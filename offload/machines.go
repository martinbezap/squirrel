package offload

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// AskHeld asks one machine which of the requested files it still has on its
// disk. The answers come in request order.
type AskHeld func(ctx context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error)

// heldBatchFiles is how many files are judged, asked about and freed at a
// time. Hashing one batch is what lies between a machine's answer and the last
// deletion that rests on it.
var heldBatchFiles = 200

// asker adds to the gate what each required machine says it has now.
type asker struct {
	gate     *gate
	volume   string
	machines map[string]AskHeld
	// silent holds the refusal of each machine that gave no answer, which is
	// then asked no more.
	silent map[string]Failure
}

// refusals returns each row's refusals, one per refusing target in policy
// order. A required target that the config declares as a destination is judged
// by the records alone.
func (a *asker) refusals(ctx context.Context, rows []store.FileRow) ([][]Failure, error) {
	out := make([][]Failure, len(rows))
	for i, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var err error
		if out[i], err = a.gate.check(ctx, row); err != nil {
			return nil, fmt.Errorf("gate %s: %w", row.Path, err)
		}
	}
	require := a.gate.require
	for _, target := range require {
		if a.gate.dests[target] != nil {
			continue
		}
		if err := a.confirm(ctx, target, rows, out); err != nil {
			return nil, err
		}
	}
	for _, failures := range out {
		slices.SortStableFunc(failures, func(x, y Failure) int {
			return cmp.Compare(slices.Index(require, x.Target), slices.Index(require, y.Target))
		})
	}
	return out, nil
}

// confirm adds target's refusal to every row it can't be counted on for. A
// target the config names no machine for refuses every row. A machine is asked
// about the rows its records pass.
func (a *asker) confirm(ctx context.Context, target string, rows []store.FileRow, out [][]Failure) error {
	ofTarget := func(f Failure) bool { return f.Target == target }
	if a.machines[target] == nil {
		for i := range out {
			out[i] = append(slices.DeleteFunc(out[i], ofTarget), noMachineFailure(target))
		}
		return nil
	}
	var asked []int
	req := syncproto.HeldRequest{Volume: a.volume}
	for i, row := range rows {
		if !slices.ContainsFunc(out[i], ofTarget) {
			asked = append(asked, i)
			req.Files = append(req.Files, syncproto.HeldFile{Path: row.Path, Blake3Hex: hex.EncodeToString(row.Blake3)})
		}
	}
	if len(asked) == 0 {
		return nil
	}
	answers, silent, err := a.ask(ctx, target, req)
	if err != nil {
		return err
	}
	for n, i := range asked {
		switch {
		case silent != nil:
			out[i] = append(out[i], *silent)
		case !answers[n].Held:
			out[i] = append(out[i], notHeldFailure(target, answers[n].Why))
		}
	}
	return nil
}

// ask returns the machine's answers, or the refusal that stands for all of
// them when it gives none. A cancelled command returns the error.
func (a *asker) ask(ctx context.Context, target string, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, *Failure, error) {
	if f, ok := a.silent[target]; ok {
		return nil, &f, nil
	}
	answers, err := a.machines[target](ctx, req)
	if err == nil && len(answers) != len(req.Files) {
		err = fmt.Errorf("%d answers for %d files", len(answers), len(req.Files))
	}
	if err == nil {
		return answers, nil, nil
	}
	if ctx.Err() != nil {
		return nil, nil, fmt.Errorf("ask %s which files it has: %w", target, err)
	}
	f := noAnswerFailure(target, err)
	a.silent[target] = f
	return nil, &f, nil
}

func notHeldFailure(target, why string) Failure {
	f := Failure{
		Target:  target,
		Kind:    FailureNotHeld,
		Summary: fmt.Sprintf("%s no longer has this file as this machine sent it", target),
		Advice:  fmt.Sprintf("once %s has indexed, the next sync from this machine puts the file there again, or reports why it can't", target),
		Detail:  why,
	}
	if why == syncproto.HeldWhyFreeing {
		f.Summary = fmt.Sprintf("%s says it is freeing files of this volume, so nothing is freed on its proof", target)
		f.Advice = fmt.Sprintf(`run offload again when that has ended; if %s runs none, its endpoint leads to this machine, or a stopped run is open there (see "squirrel runs fail")`, target)
	}
	return f
}

// noAnswerFailure tells a machine that can't be reached from one that answers
// with something else than the files it has.
func noAnswerFailure(target string, err error) Failure {
	f := Failure{Target: target, Kind: FailureNoAnswer, Detail: err.Error()}
	if errors.As(err, new(*url.Error)) {
		f.Summary = fmt.Sprintf("%s can't be reached, so nothing is freed on its proof", target)
		f.Advice = fmt.Sprintf("run offload again once this machine can connect to %s", target)
		return f
	}
	f.Summary = fmt.Sprintf("%s gave no answer about the files it still has, so nothing is freed on its proof", target)
	f.Advice = fmt.Sprintf(`fix what %s reports below; "status 404" means that it runs an older squirrel and needs the update`, target)
	return f
}

func noMachineFailure(target string) Failure {
	return Failure{
		Target:  target,
		Kind:    FailureNoAnswer,
		Summary: fmt.Sprintf("the config names no machine %s to ask, so nothing is freed on its proof", target),
		Advice:  fmt.Sprintf("declare %s under [nodes], or take it out of offload_requires", target),
		Detail:  fmt.Sprintf("the config declares neither [nodes.%s] nor [destinations.%s]", target, target),
	}
}
