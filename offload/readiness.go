package offload

import (
	"context"
	"database/sql"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// ReadinessOptions selects the volume and durability policy for a
// Readiness evaluation. It mirrors the durability-relevant subset of
// Options: no path/age selectors (readiness is always whole-volume) and no
// DryRun flag (readiness never touches disk or opens a run).
type ReadinessOptions struct {
	// VolumeID is the local volumes row the gate is evaluated against.
	VolumeID int64
	// Require is the volume's offload_requires policy. Empty means the
	// volume has no offload policy, and Readiness reports Applicable=false
	// without evaluating anything.
	Require []string
	// RequireDests and KeyRefusal are as in Options.
	RequireDests map[string]*config.Destination
	KeyRefusal   KeyRefusal
	// MaxEvidenceAge is the volume's offload_max_evidence_age; it feeds the
	// same time-based staleness gate an offload would apply. Zero disables
	// the staleness policy.
	MaxEvidenceAge time.Duration
}

// ReadinessReport totals what an offload of the whole volume would move
// right now. OffloadableFiles/Bytes are the subset of the present set that
// passes the durability gate; PresentFiles/Bytes are the whole gated
// candidate set, so a UI can render "N of M".
type ReadinessReport struct {
	// Applicable is false when the volume declares no offload policy — the
	// caller can then distinguish "nothing offloadable" from "offload not
	// configured here" without inspecting the totals.
	Applicable       bool
	OffloadableFiles int
	OffloadableBytes int64
	PresentFiles     int
	PresentBytes     int64
	// RefusedFiles counts, per required target, the present files the gate
	// refuses there.
	RefusedFiles map[string]int
}

// Readiness reports how many present files, and how many bytes, currently
// pass the offload gate for the volume — the "N GB offloadable now"
// decision-support number (friction log F17) without the side effects of
// `offload --dry-run`. It reads only the local index (durability vectors,
// recorded fingerprints), opens no run, reads no disk bytes, validates no
// volume marker, and deletes nothing, so it is safe to call from a
// read-only introspection surface at any time.
//
// The gate is evaluated exactly as Offload's dry-run path evaluates it —
// same loadGate, same present-and-not-reserved candidate predicate, same
// per-file check — so the totals match what an offload would actually move.
// Totals are order-independent, so this walks the index map in a single
// pass rather than building and sorting an intermediate candidate slice.
func Readiness(ctx context.Context, s *store.Store, opts ReadinessOptions) (ReadinessReport, error) {
	if len(opts.Require) == 0 {
		return ReadinessReport{Applicable: false}, nil
	}
	now := time.Now()
	g, err := loadGate(ctx, s, opts.VolumeID, opts.Require, opts.RequireDests, opts.KeyRefusal, now.UnixNano(), opts.MaxEvidenceAge)
	if err != nil {
		return ReadinessReport{}, err
	}
	rows, err := s.LoadVolumeIndex(ctx, opts.VolumeID)
	if err != nil {
		return ReadinessReport{}, err
	}
	if err := g.readInBulk(ctx, presentContents(rows)); err != nil {
		return ReadinessReport{}, err
	}
	rep := ReadinessReport{Applicable: true, RefusedFiles: map[string]int{}}
	for p, row := range rows {
		if err := ctx.Err(); err != nil {
			return ReadinessReport{}, err
		}
		if row.Status != store.StatusPresent || underReservedSubtree(p) {
			continue
		}
		rep.PresentFiles++
		rep.PresentBytes += row.SizeBytes
		failures, err := g.check(ctx, row)
		if err != nil {
			return ReadinessReport{}, err
		}
		for _, f := range failures {
			rep.RefusedFiles[f.Target]++
		}
		if len(failures) == 0 {
			rep.OffloadableFiles++
			rep.OffloadableBytes += row.SizeBytes
		}
	}
	return rep, nil
}

func presentContents(rows map[string]store.FileRow) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		if row.Status == store.StatusPresent {
			ids = append(ids, row.ContentID)
		}
	}
	return ids
}

// readInBulk reads the introduction runs and the verified records on each
// required destination of contentIDs at once, for a gate that only counts.
func (g *gate) readInBulk(ctx context.Context, contentIDs []int64) error {
	runs, err := g.store.ContentIntroductionRunIDs(ctx, g.volumeID, contentIDs)
	if err != nil {
		return err
	}
	proofs := make(map[string]map[int64][][]string, len(g.require))
	for _, target := range g.require {
		if g.dests[target] == nil {
			continue
		}
		if proofs[target], err = g.store.ContentProofKeysOn(ctx, target, contentIDs); err != nil {
			return err
		}
	}
	g.introductionRun = func(_ context.Context, contentID int64) (int64, error) {
		run, ok := runs[contentID]
		if !ok {
			return 0, sql.ErrNoRows
		}
		return run, nil
	}
	g.readProofKeys = func(_ context.Context, contentID int64, target string) ([][]string, error) {
		return proofs[target][contentID], nil
	}
	return nil
}
