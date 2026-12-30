package offload

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"slices"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// AskHeld asks one machine which of the requested files it still has on its
// disk, reading each in full first where the request says so. The answers come
// in request order.
type AskHeld func(ctx context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error)

// heldBatchFiles and heldBatchBytes are how many files, of how many bytes, are
// judged, asked about and freed at a time. A larger file is a group of its own.
var (
	heldBatchFiles       = 200
	heldBatchBytes int64 = 1 << 30
)

// groups splits rows, in order, into the groups that are judged at a time.
func groups(rows []store.FileRow) [][]store.FileRow {
	var out [][]store.FileRow
	start, size := 0, int64(0)
	for i, row := range rows {
		if i > start && (i-start == heldBatchFiles || size+row.SizeBytes > heldBatchBytes) {
			out = append(out, rows[start:i])
			start, size = i, 0
		}
		size += row.SizeBytes
	}
	if start < len(rows) {
		out = append(out, rows[start:])
	}
	return out
}

// asker adds to the gate what each required destination shows and each required
// machine says it has now.
type asker struct {
	gate     *gate
	volume   string
	machines map[string]AskHeld
	looks    map[string]Look
	dir      *os.Root
	// trusting leaves the records to decide alone.
	trusting bool
	// reads has each machine read a file in full before it says that it has it.
	reads bool
	// silent holds the refusal of each target that gave no answer, which is
	// then asked no more.
	silent map[string]Failure
	// name puts the run into the folder's marker, before the first file goes.
	name func() error
}

// refusals returns each row's refusals, one per refusing target. With read the
// machines read the files.
func (a *asker) refusals(ctx context.Context, rows []store.FileRow, read bool) ([][]Failure, error) {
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
	if a.trusting {
		return out, nil
	}
	for _, target := range a.gate.require {
		if f, away := a.silent[target]; away {
			for _, i := range unrefused(target, out) {
				out[i] = append(out[i], f)
			}
			continue
		}
		var err error
		if a.gate.dests[target] != nil {
			err = a.look(ctx, target, rows, out)
		} else {
			err = a.confirm(ctx, target, rows, out, read)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// unrefused returns the indexes of the files that target has not refused.
func unrefused(target string, failures [][]Failure) []int {
	ofTarget := func(f Failure) bool { return f.Target == target }
	var out []int
	for i := range failures {
		if !slices.ContainsFunc(failures[i], ofTarget) {
			out = append(out, i)
		}
	}
	return out
}

// probes are the empty folders of one random name that stand in the volume for
// a moment, to tell whether a target looks at the volume's own folders.
type probes struct {
	dir  *os.Root
	name string
	// made holds their volume-relative paths.
	made map[string]bool
}

func (a *asker) newProbes() probes {
	return probes{dir: a.dir, name: volmark.ProbePrefix + rand.Text(), made: map[string]bool{}}
}

// in is the volume-relative path of the probe folder in folder.
func (p probes) in(folder string) string { return path.Join(folder, p.name) }

func (p probes) put(folder string) error {
	empty := p.in(folder)
	if p.made[empty] {
		return nil
	}
	if err := p.dir.Mkdir(empty, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	p.made[empty] = true
	return nil
}

func (p probes) remove() {
	for empty := range p.made {
		_ = p.dir.Remove(empty)
	}
}

// putBeside puts a probe folder beside each file that target has not refused,
// and refuses those whose folder takes none.
func (p probes) putBeside(target string, rows []store.FileRow, out [][]Failure) {
	for _, i := range unrefused(target, out) {
		if err := p.put(path.Dir(rows[i].Path)); err != nil {
			out[i] = append(out[i], noProbeFailure(target, err))
		}
	}
}

func noProbeFailure(target string, err error) Failure {
	return Failure{Target: target, Kind: FailureNoAnswer, Detail: err.Error(),
		Summary: fmt.Sprintf("this machine can't make an empty folder in the volume, which %s has to be asked about", target),
		Advice:  "if the folder is gone, run `squirrel index`; else let this machine write to it, or free space on its disk, then run offload again"}
}

// confirm asks target about the rows its records pass, and adds its refusal to
// each of those it can't be counted on for. It also asks about an empty folder
// put into each of their folders: a target that sees one looks at that folder.
func (a *asker) confirm(ctx context.Context, target string, rows []store.FileRow, out [][]Failure, read bool) error {
	p := a.newProbes()
	defer p.remove()
	p.putBeside(target, rows, out)
	asked := unrefused(target, out)
	if len(asked) == 0 {
		return nil
	}
	req := syncproto.HeldRequest{Volume: a.volume, Read: read}
	for _, i := range asked {
		req.Files = append(req.Files, syncproto.HeldFile{Path: rows[i].Path, Blake3Hex: hex.EncodeToString(rows[i].Blake3)})
		req.ReadBytes += rows[i].SizeBytes
	}
	answerOf := map[string]int{}
	for empty := range p.made {
		answerOf[empty] = len(req.Files)
		req.Files = append(req.Files, syncproto.HeldFile{Path: empty, Blake3Hex: hex.EncodeToString(make([]byte, 32))})
	}
	answers, silent, err := heard(ctx, a, target, len(req.Files), noAnswerFailure, func() ([]syncproto.HeldAnswer, error) {
		return a.machines[target](ctx, req)
	})
	if err != nil {
		return err
	}
	for n, i := range asked {
		switch {
		case silent != nil:
			out[i] = append(out[i], *silent)
		case answers[answerOf[p.in(path.Dir(rows[i].Path))]].Why == syncproto.HeldWhyFolder:
			out[i] = append(out[i], Failure{Target: target, Kind: FailureNotHeld, Detail: "it has the empty folder made next to the file",
				Summary: fmt.Sprintf("%s looks at this very folder, so it is no second copy and nothing is freed on it", target),
				Advice:  fmt.Sprintf("give %[1]s or this machine a folder of its own; if the endpoint of %[1]s leads to this machine, correct that", target)})
		case !answers[n].Held:
			out[i] = append(out[i], notHeldFailure(target, answers[n].Why))
		}
	}
	return nil
}

// heard returns what target answered about files of them, or the refusal that
// stands for all of them when there is no answer, and then for every later
// file. A cancelled command returns the error.
func heard[T any](ctx context.Context, a *asker, target string, files int, refusal func(string, error) Failure, ask func() ([]T, error)) ([]T, *Failure, error) {
	answers, err := ask()
	if err == nil && len(answers) != files {
		err = fmt.Errorf("%d answers for %d files", len(answers), files)
	}
	if err == nil {
		return answers, nil, nil
	}
	if ctx.Err() != nil {
		return nil, nil, fmt.Errorf("ask %s which files it has: %w", target, err)
	}
	f := refusal(target, err)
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
		f.Summary = fmt.Sprintf("%s says it is offloading files of this volume, so nothing is freed on its proof", target)
		f.Advice = fmt.Sprintf(`run offload again when that has ended; if %s runs none, its endpoint leads to this machine, or a stopped run is open there (see "squirrel runs fail")`, target)
	}
	return f
}

// noAnswerFailure tells a machine that can't be reached from one that answers
// with something else than the files it has.
func noAnswerFailure(target string, err error) Failure {
	f := Failure{Target: target, Kind: FailureNoAnswer, Detail: err.Error()}
	if errors.Is(err, syncproto.ErrReadNotFinished) {
		f.Summary = fmt.Sprintf("%s did not finish reading in time, so nothing is freed on its proof", target)
		f.Advice = fmt.Sprintf("run offload again; if it happens again, look at the disk of %s", target)
		return f
	}
	if errors.As(err, new(*url.Error)) {
		f.Summary = fmt.Sprintf("%s can't be reached, so nothing is freed on its proof", target)
		f.Advice = fmt.Sprintf("run offload again once this machine can connect to %s", target)
		return f
	}
	f.Summary = fmt.Sprintf("%s gave no answer about the files it still has, so nothing is freed on its proof", target)
	f.Advice = fmt.Sprintf(`fix what %s reports below; "status 404" means that it runs an older squirrel and needs the update`, target)
	return f
}
