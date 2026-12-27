// Package offload deletes local file bytes whose content is provably
// durable on every target the volume's offload policy requires. It is
// the only place squirrel ever deletes user data: the gate is evaluated
// against the local index (the durability version vectors in
// destination_run_ids that this node recorded itself), right before the files go
// each required destination is looked at and each required machine is asked
// which of them it still has, every candidate is re-verified against the on-disk
// bytes and judged by the gate once more immediately before the unlink, and the
// operation is recorded as a kind='offload' run with each touched row flipped
// present → offloaded.
package offload

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// Options shapes one Offload invocation.
type Options struct {
	// Name is the config-declared volume name.
	Name string
	// Paths are volume-relative path or prefix selectors. A selector
	// matches the file at exactly that path plus every file under it as
	// a directory prefix; "." selects the whole volume. Multiple
	// selectors are ORed.
	Paths []string
	// OlderThan, when positive, narrows the selection to files whose
	// indexed mtime is older than now − OlderThan. ANDed with Paths.
	OlderThan time.Duration
	// Require is the volume's offload policy: the target names whose
	// durability vectors must each cover a file's content origin before
	// its bytes may be deleted. Offload refuses to run when empty — the
	// policy is an explicit precondition, there is no default target
	// set.
	Require []string
	// RequireDests carries the resolved destination config for each
	// required target that is configured locally, keyed by target name.
	// Entries for other names are ignored.
	// Offload consults it up front to fail fast when a required target is
	// structurally incapable of ever satisfying the durability gate (see
	// checkTargetsCanGate), and the gate reads a target in it as a
	// destination and any other as a peer node (see
	// store.DestinationRunID.CountsAsProof). On an encrypted one, only upload
	// records that name their keys count.
	RequireDests map[string]*config.Destination
	// KeyRefusal judges the keys an upload record names. Without it, no file
	// that needs a key is deleted.
	KeyRefusal KeyRefusal
	// Machines holds, per peer node name, the way to ask that node which of
	// the files it still has. Offload refuses to run while a required target is
	// in neither RequireDests nor Machines.
	Machines map[string]AskHeld
	// Looks holds, per destination name, the way to look at it. Nothing is freed
	// on a required destination without one.
	Looks map[string]Look
	// TrustLastSync, when set, leaves the records to decide alone: no
	// destination is looked at and no machine asked. It is told which required
	// targets that is before the first file goes.
	TrustLastSync func([]Unlooked)
	// MaxEvidenceAge, when positive, refuses any required target whose
	// durability evidence was last re-verified longer ago than this in
	// wall-clock time (issue #131). Zero disables the time-based
	// staleness policy — the opt-in default, so the version-vector gate
	// behaves exactly as before.
	MaxEvidenceAge time.Duration
	// DryRun evaluates and reports the per-file gate decisions, with the looks
	// and the machines' answers: no runs row, no file reads
	// here, no deletions, no status flips. Disk-drift checks only happen on
	// a real run, immediately before each unlink.
	DryRun bool
}

// Outcome classifies one file's result.
type Outcome int

const (
	// OutcomeOffloaded: the gate passed, the on-disk bytes matched the
	// index exactly, and the file was unlinked and recorded (in dry-run
	// mode: the gate passed and the file would be offloaded).
	OutcomeOffloaded Outcome = iota
	// OutcomeNotDurable: at least one required target's vector fails to
	// cover the file's content origin; nothing was touched.
	OutcomeNotDurable
	// OutcomeDrift: the on-disk state disagrees with the indexed row
	// (presence, type, size, mtime, or content hash) — the disk is
	// newer than the index, so the file was skipped. Re-index, re-sync,
	// and re-run to offload it.
	OutcomeDrift
	// OutcomeError: an operational failure, such as a failed open or unlink,
	// kept the file from being offloaded; details in Detail.
	OutcomeError
)

// FileResult is one per-file decision; Results are reported in path
// order.
type FileResult struct {
	Path    string
	Outcome Outcome
	// Failures carries the per-target gate refusals for
	// OutcomeNotDurable — one entry per failing required target. Empty for
	// every other outcome.
	Failures []Failure
	// Detail carries the single drift or operational-error explanation
	// for OutcomeDrift and OutcomeError. Empty otherwise.
	Detail string
}

// Report summarises one Offload invocation. Offloaded + NotDurable +
// Drift + Errors equals len(Results).
type Report struct {
	// RunID is the kind='offload' runs row recorded for this
	// invocation. Zero in dry-run mode.
	RunID      int64
	Offloaded  int
	NotDurable int
	Drift      int
	Errors     int
	Results    []FileResult
	// Blocked aggregates the gate refusals by (target, cause) with a
	// count each, so a large volume reports "25 files blocked by X"
	// rather than repeating one explanation per file. A file refused by
	// several targets appears in one group per target, so the counts can
	// sum to more than NotDurable.
	Blocked []BlockedGroup
	// Requirements reports, per offload_requires target in policy order,
	// how many evaluated files it already covers and how many it blocks —
	// the affirmative half of the report, which is what separates "one
	// target away" from "nothing is durable anywhere".
	Requirements []RequirementStatus
	// SelectorMisses lists path selectors that matched no present file
	// — usually a typo'd path — so a no-op invocation explains itself.
	SelectorMisses []string
	// FinishErr is set when the terminal runs-row write failed; the
	// per-file work already happened and stands.
	FinishErr error
}

func (r *Report) record(res FileResult) {
	switch res.Outcome {
	case OutcomeOffloaded:
		r.Offloaded++
	case OutcomeNotDurable:
		r.NotDurable++
	case OutcomeDrift:
		r.Drift++
	case OutcomeError:
		r.Errors++
	}
	r.Results = append(r.Results, res)
}

// Offload runs the durability-gated deletion against the volume rooted
// at root. Per-file refusals (gate failures, disk drift) are reported
// on the Report and never abort the run; per-file operational errors
// are likewise reported and counted, leaving the runs row 'partial'. A
// returned error is fatal — preconditions failed or the run had to stop
// — and finalises the runs row as 'failed', unless somebody else has ended
// it, with whatever per-file progress the Report carries.
func Offload(ctx context.Context, s *store.Store, root string, opts Options) (report Report, err error) {
	selectors, err := validateOptions(opts)
	if err != nil {
		return Report{}, err
	}
	if err := checkTargetsCanGate(opts.Require, opts.RequireDests, opts.Machines); err != nil {
		return Report{}, err
	}
	vol, err := resolveVolume(ctx, s, opts.Name, root)
	if err != nil {
		return Report{}, err
	}
	if !opts.DryRun {
		release, err := lockOffload(s, vol.ID)
		if err != nil {
			return Report{}, fmt.Errorf("offload of %s refused: %w", opts.Name, err)
		}
		defer release()
	}
	now := time.Now()
	g, err := loadGate(ctx, s, vol.ID, opts.Require, opts.RequireDests, opts.KeyRefusal, now.UnixNano(), opts.MaxEvidenceAge)
	if err != nil {
		return Report{}, err
	}
	rows, err := s.LoadVolumeIndex(ctx, vol.ID)
	if err != nil {
		return Report{}, err
	}
	candidates, misses := selectCandidates(rows, selectors, opts.OlderThan, now)
	report.SelectorMisses = misses
	a, err := newAsker(ctx, g, opts)
	if err != nil {
		return Report{}, err
	}

	if opts.DryRun {
		err := evaluateOnly(ctx, a, candidates, &report)
		report.summarise(opts.Require)
		return report, err
	}

	runID, err := beginRun(ctx, s, vol.ID, opts.Name)
	if err != nil {
		return report, err
	}
	report.RunID = runID
	defer func() { finishRun(context.WithoutCancel(ctx), s, runID, &report, err) }()
	required := store.RunAuditEntry{RunID: runID, Transition: store.TransitionOffloadRequire, Note: strings.Join(opts.Require, " ")}
	if err := s.AppendRunAudit(ctx, required); err != nil {
		return report, err
	}

	err = offloadFiles(ctx, a, root, runID, candidates, &report)
	report.summarise(opts.Require)
	return report, err
}

// lockOffload keeps the index in place with its records, and the folder from a
// second offload, until release.
func lockOffload(s *store.Store, volumeID int64) (release func(), err error) {
	index, err := s.ShareIndex()
	if err != nil {
		return nil, err
	}
	folder, err := s.LockOffload(volumeID)
	if err != nil {
		_ = index.Close()
		return nil, err
	}
	return func() { _, _ = folder.Close(), index.Close() }, nil
}

// newAsker is the asker opts asks for. A trusting one first tells which targets
// it leaves alone.
func newAsker(ctx context.Context, g *gate, opts Options) (*asker, error) {
	a := &asker{
		gate: g, volume: opts.Name, machines: opts.Machines, looks: opts.Looks,
		trusting: opts.TrustLastSync != nil, silent: map[string]Failure{},
	}
	if !a.trusting {
		return a, nil
	}
	unlooked, err := g.unlooked(ctx)
	if err != nil {
		return nil, err
	}
	opts.TrustLastSync(unlooked)
	return a, nil
}

// validateOptions enforces the two invocation preconditions — an
// explicit policy and an explicit selector — and normalises the path
// selectors.
func validateOptions(opts Options) ([]string, error) {
	if len(opts.Require) == 0 {
		return nil, fmt.Errorf("volume %q declares no offload policy; offload refuses to delete without an explicit list of required targets (offload_requires)", opts.Name)
	}
	if opts.OlderThan < 0 {
		return nil, fmt.Errorf("--older-than %s is negative; the age cutoff must be a positive duration", opts.OlderThan)
	}
	if len(opts.Paths) == 0 && opts.OlderThan == 0 {
		return nil, errors.New(`offload needs a selector: volume-relative paths/prefixes ("." for the whole volume) and/or an --older-than age`)
	}
	return cleanSelectors(opts.Paths)
}

// cleanSelectors normalises the volume-relative selectors and refuses
// anything that could reach outside the volume root.
func cleanSelectors(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			return nil, errors.New(`empty path selector (use "." to select the whole volume)`)
		}
		if filepath.IsAbs(p) {
			return nil, fmt.Errorf("selector %q must be volume-relative", p)
		}
		c := path.Clean(filepath.ToSlash(p))
		if c == ".." || strings.HasPrefix(c, "../") {
			return nil, fmt.Errorf("selector %q escapes the volume root", p)
		}
		if c == "." && strings.Contains(p, "..") {
			return nil, fmt.Errorf(`selector %q collapses to the whole volume; spell out "." to select everything`, p)
		}
		out = append(out, c)
	}
	return out, nil
}

// resolveVolume looks up the volume row by its config-declared name and
// cross-checks both identities the deletion is about to trust: the DB
// row's recorded path must equal the root the caller resolved from
// config, and the on-disk .squirrel-volume marker must name this
// volume. Either mismatch means config, index, and disk disagree about
// what tree this is — exactly the state in which a delete must refuse.
func resolveVolume(ctx context.Context, s *store.Store, name, root string) (store.Volume, error) {
	v, err := s.GetVolumeByName(ctx, name)
	if err != nil {
		if store.IsNotFound(err) {
			return store.Volume{}, fmt.Errorf("volume %q has no index rows; index it before offloading", name)
		}
		return store.Volume{}, fmt.Errorf("lookup volume %q: %w", name, err)
	}
	if v.Path != root {
		return store.Volume{}, fmt.Errorf("volume %q is at %q in the DB but config says %q — resolve the conflict before offloading", name, v.Path, root)
	}
	if err := volmark.Validate(root, name); err != nil {
		return store.Volume{}, fmt.Errorf("volume marker at %s: %w", root, err)
	}
	return v, nil
}

// reservedSubtrees are the squirrel-owned directories.
// They are excluded from sync transfers and from
// AdvanceDestinationVector's present set, so a row under them can carry
// an origin coordinate the vectors cover through *other* paths' content
// even though these bytes never travelled — the gate math is unsound
// for them, and they hold preserved history besides. Offload never
// selects them.
var reservedSubtrees = []string{
	".squirrel-history",
	".squirrel-conflicts",
	".squirrel-restore-history",
	".squirrel-index",
	".squirrel-staging",
}

func underReservedSubtree(p string) bool {
	for _, r := range reservedSubtrees {
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}
	return false
}

// selectCandidates filters the volume's live rows down to the offload
// candidates: status 'present', outside the reserved subtrees, matching at
// least one path selector (none means every path), and — when olderThan
// is set — with an indexed mtime older than the cutoff. The age cutoff
// is applied after selector-hit tracking so a selector that only
// matched younger files still counts as matched. Candidates come back
// in path order for deterministic reports.
func selectCandidates(rows map[string]store.FileRow, selectors []string, olderThan time.Duration, now time.Time) ([]store.FileRow, []string) {
	ageFiltered := olderThan > 0
	var cutoffNs int64
	if ageFiltered {
		cutoffNs = now.Add(-olderThan).UnixNano()
	}
	hit := make(map[string]bool, len(selectors))
	var out []store.FileRow
	for p, row := range rows {
		if row.Status != store.StatusPresent || underReservedSubtree(p) {
			continue
		}
		if len(selectors) > 0 {
			sel, ok := matchSelector(p, selectors)
			if !ok {
				continue
			}
			hit[sel] = true
		}
		if ageFiltered && row.MtimeNs >= cutoffNs {
			continue
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	var misses []string
	for _, sel := range selectors {
		if !hit[sel] {
			misses = append(misses, sel)
		}
	}
	return out, misses
}

// matchSelector returns the first selector that matches p: "." matches
// everything, an exact path matches itself, and any selector matches
// the files under it as a directory prefix.
func matchSelector(p string, selectors []string) (string, bool) {
	for _, sel := range selectors {
		if sel == "." || p == sel || strings.HasPrefix(p, sel+"/") {
			return sel, true
		}
	}
	return "", false
}

// evaluateOnly is the dry-run body: the decisions a real run would take now.
func evaluateOnly(ctx context.Context, a *asker, candidates []store.FileRow, report *Report) error {
	for batch := range slices.Chunk(candidates, heldBatchFiles) {
		failures, err := a.refusals(ctx, batch)
		if err != nil {
			return err
		}
		for i, row := range batch {
			if len(failures[i]) > 0 {
				report.record(FileResult{Path: row.Path, Outcome: OutcomeNotDurable, Failures: failures[i]})
				continue
			}
			report.record(FileResult{Path: row.Path, Outcome: OutcomeOffloaded})
		}
	}
	return nil
}

func beginRun(ctx context.Context, s *store.Store, volumeID int64, volumeName string) (int64, error) {
	runID, blocker, err := s.BeginOffloadRunIfClear(ctx, volumeID)
	if err != nil {
		return 0, fmt.Errorf("begin offload run: %w", err)
	}
	if blocker != nil {
		return 0, fmt.Errorf("offload of %s refused: %s run %d is already running (started %s)",
			volumeName, blocker.Kind, blocker.ID,
			time.Unix(0, blocker.StartedAtNs).UTC().Format(time.RFC3339))
	}
	return runID, nil
}

// errStopped ends a whole offload at a file's unlink: the gate can't be read,
// or the file can't be recorded offloaded, which takes an open run.
var errStopped = errors.New("offload stopped")

// gateRefusal keeps a file that the gate refuses after it passed with its batch.
type gateRefusal []Failure

func (gateRefusal) Error() string { return "the gate refuses the file" }

// markForUnlink is asked once row is hashed. It judges the file again: by the
// destinations and the machines when v has expired, and by its records, which
// can have changed since. Then it records the file offloaded and returns the
// verdict the deletion rests on. Cancelling ctx ends a repeated look, which can
// hang, and the file stays; the records are read and written through a cancel.
func (a *asker) markForUnlink(ctx context.Context, row store.FileRow, v verdict, runID int64) (verdict, error) {
	v, err := a.renew(ctx, row, v)
	inHand := context.WithoutCancel(ctx)
	failures := v.failures
	if err == nil && len(failures) == 0 {
		failures, err = a.gate.check(inHand, row)
	}
	if err != nil {
		return v, fmt.Errorf("%w: gate %s: %w", errStopped, row.Path, err)
	}
	if len(failures) > 0 {
		return v, gateRefusal(failures)
	}
	err = a.gate.store.MarkOffloaded(inHand, a.gate.volumeID, row.Path, row.ContentID, runID)
	switch {
	case errors.Is(err, store.ErrAlreadyFinished):
		return v, fmt.Errorf("%w: run %d was ended from outside; run offload again", errStopped, runID)
	case err != nil:
		return v, fmt.Errorf("%w: %w", errStopped, err)
	}
	return v, nil
}

// offloadFile deletes the file of row when v, the verdict of its batch, has
// nothing against it, and the disk and markForUnlink allow it. An error ends the
// whole offload.
func (a *asker) offloadFile(ctx context.Context, dir *os.Root, buf []byte, row store.FileRow, v verdict, runID int64) (FileResult, error) {
	if len(v.failures) > 0 {
		return FileResult{Path: row.Path, Outcome: OutcomeNotDurable, Failures: v.failures}, nil
	}
	inHand := context.WithoutCancel(ctx)
	drift, err := verifyAndRemove(dir, row, buf,
		func() (err error) { v, err = a.markForUnlink(ctx, row, v, runID); return err },
		func() error {
			if a.expired(v) {
				return gateRefusal(tooSlow(a.gate.require))
			}
			return nil
		},
		func() error { return a.gate.store.UnmarkOffloaded(inHand, row, runID) })
	var refused gateRefusal
	switch {
	case errors.As(err, &refused):
		return FileResult{Path: row.Path, Outcome: OutcomeNotDurable, Failures: refused}, nil
	case errors.Is(err, errStopped):
		return FileResult{}, err
	case err != nil:
		return FileResult{Path: row.Path, Outcome: OutcomeError, Detail: err.Error()}, nil
	case drift != "":
		return FileResult{Path: row.Path, Outcome: OutcomeDrift, Detail: drift}, nil
	}
	return FileResult{Path: row.Path, Outcome: OutcomeOffloaded}, nil
}

// finishRun finalises the kind='offload' runs row: 'failed' carrying
// the fatal error, 'partial' when any per-file operation errored, and
// 'success' otherwise (skipped files are decisions, so a run that only
// skipped is still a success). file_count records how many files were
// actually offloaded, and so does changed_count — an offloaded row is a
// files-row flip, and a run that only skipped changed nothing (#182). A
// failed terminal write is surfaced on the report — the per-file flips
// already committed individually and stand.
func finishRun(ctx context.Context, s *store.Store, runID int64, report *Report, fatalErr error) {
	status, errMsg := store.RunStatusSuccess, ""
	switch {
	case fatalErr != nil:
		status, errMsg = store.RunStatusFailed, fatalErr.Error()
	case report.Errors > 0:
		status = store.RunStatusPartial
	}
	offloaded := int64(report.Offloaded)
	if err := s.FinishRunChanged(ctx, runID, status, errMsg, offloaded, offloaded); err != nil {
		report.FinishErr = fmt.Errorf("finish offload run %d: %w", runID, err)
	}
}

// offloadFiles is the real-run body. Each batch is judged, its destinations
// looked at and its machines asked, before its files go. A file that passed is
// verified on disk, judged once more, flipped present → offloaded with
// last_seen_run_id = the offload run, and then unlinked. The record comes before
// the unlink, so that whatever stops this process, the file is on disk or
// recorded offloaded. A process that dies between the two leaves an 'offloaded'
// row whose file is on disk, which the next index run records 'present' again.
// Ctrl-C finishes the file in hand, unless it has to be looked at again, and
// stops the offload before the next.
func offloadFiles(ctx context.Context, a *asker, root string, runID int64, candidates []store.FileRow, report *Report) error {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open volume root: %w", err)
	}
	defer func() { _ = dir.Close() }()

	buf := make([]byte, hashReadBufferSize)
	for batch := range slices.Chunk(candidates, heldBatchFiles) {
		verdicts, err := a.judge(ctx, batch)
		if err != nil {
			return err
		}
		for i, row := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			result, err := a.offloadFile(ctx, dir, buf, row, verdicts[i], runID)
			if err != nil {
				return err
			}
			report.record(result)
		}
	}
	return nil
}
