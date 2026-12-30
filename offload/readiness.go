package offload

import (
	"context"
	"database/sql"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
)

// ReadinessOptions selects the volume and durability policy for a
// Readiness evaluation. It mirrors the durability-relevant subset of
// Options: no path/age selectors (readiness is always whole-volume) and no
// DryRun flag (readiness never touches disk or opens a run).
type ReadinessOptions struct {
	// VolumeID is the local volumes row the gate is evaluated against.
	VolumeID int64
	// Index is the volume's rows when the caller has read them already.
	Index *Index
	// Require is the volume's offload_requires policy. Empty means the
	// volume has no offload policy, and Readiness reports Applicable=false
	// without evaluating anything.
	Require []string
	// RequireDests and KeyRefusal are as in Options.
	RequireDests map[string]*config.Destination
	KeyRefusal   KeyRefusal
	// Nodes is the config's node table. A required name that is in neither
	// RequireDests nor Nodes refuses every file.
	Nodes map[string]*config.Node
	// MaxEvidenceAge is the volume's offload_max_evidence_age; it feeds the
	// same time-based staleness gate an offload would apply. Zero disables
	// the staleness policy.
	MaxEvidenceAge time.Duration
	// MinAge is the volume's offload_min_age, as in Options.
	MinAge time.Duration
}

// ReadinessReport totals what this machine's records let an offload of the
// whole volume move right now. OffloadableFiles/Bytes are the subset of the
// present set that passes the durability gate and is old enough, an upper limit
// for what an offload frees when a machine is required; PresentFiles/Bytes are
// the whole gated candidate set, so a UI can render "N of M".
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
// The gate is Offload's own — same loadGate, same present-and-not-reserved
// candidate predicate, same per-file check, and the same refusal of a name
// declared nowhere. Offload also asks each required machine what it still has,
// so the totals are an upper limit there.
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
	idx := opts.Index
	if idx == nil {
		if idx, err = LoadIndex(ctx, s, opts.VolumeID); err != nil {
			return ReadinessReport{}, err
		}
	}
	if err := g.readInBulk(ctx, idx); err != nil {
		return ReadinessReport{}, err
	}
	rep := ReadinessReport{Applicable: true, RefusedFiles: map[string]int{}}
	for p, row := range idx.Rows {
		if err := ctx.Err(); err != nil {
			return ReadinessReport{}, err
		}
		if row.Status != store.StatusPresent || UnderReservedSubtree(p) || sqlitefiles.SideFile(p, idx.Rows) {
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
		if len(failures) == 0 && oldEnough(row, opts.MinAge, now) {
			rep.OffloadableFiles++
			rep.OffloadableBytes += row.SizeBytes
		}
	}
	rep.refuseDeclaredNowhere(opts)
	return rep, nil
}

func (rep *ReadinessReport) refuseDeclaredNowhere(opts ReadinessOptions) {
	for _, name := range opts.Require {
		if declaredNowhere(name, opts.RequireDests, opts.Nodes) {
			rep.RefusedFiles[name] = rep.PresentFiles
			rep.OffloadableFiles, rep.OffloadableBytes = 0, 0
		}
	}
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

func (g *gate) readInBulk(ctx context.Context, idx *Index) error {
	contentIDs := presentContents(idx.Rows)
	var err error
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
		run, ok := idx.introduced[contentID]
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
