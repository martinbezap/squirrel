package status

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// lateFactor is how many cadence periods a pair may fall behind before its
// staleness reads red rather than amber. Within one cadence is on-time
// (green); up to lateFactor cadences is late (amber); beyond is a
// destination that has effectively stopped (red).
const lateFactor = 3

// Options tunes Build.
type Options struct {
	// KnownTallies, when not nil, stands in for the offload count of every
	// volume: a volume it names reads that tally, and any other reads as having
	// no current count. Nil counts each volume now, which loads its whole index
	// and runs the offload gate over every present file.
	KnownTallies map[string]OffloadReadiness
}

// Build produces the status Report for this node with every volume counted
// now — the CLI's view and the default. See BuildWithOptions for the tunable
// form the TUI uses.
func Build(ctx context.Context, s *store.Store, cfg *config.Config) (Report, error) {
	return BuildWithOptions(ctx, s, cfg, Options{})
}

// BuildWithOptions produces the status Report for this node: every
// config-declared volume with its per-target coverage and durability. It is
// read-only — no run rows, no disk reads, no mutation — so it is safe to
// call from any introspection surface at any time. cfg is the source of
// truth for which volumes and targets should exist; the store supplies the
// observations.
func BuildWithOptions(ctx context.Context, s *store.Store, cfg *config.Config, opts Options) (Report, error) {
	rep := Report{Now: time.Now()}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("look up self node: %w", err)
	}
	alarms, err := s.ListDestinationAlarms(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("list destination alarms: %w", err)
	}
	alarmByDest := indexAlarms(alarms)
	rep.UntargetedAlarms = untargetedAlarms(cfg, alarms)
	if rep.ConfigDrift, err = configDrift(ctx, s, rep.Now); err != nil {
		return Report{}, err
	}
	var refusal offload.KeyRefusal
	if rep.Keys, refusal, err = buildKeys(ctx, s, cfg, rep.Now); err != nil {
		return Report{}, err
	}
	history, err := s.VerifyHistory(ctx)
	if err != nil {
		return Report{}, err
	}
	judge := verifyJudge{store: s, cfg: cfg, history: history, now: rep.Now}
	for _, name := range sortedVolumeNames(cfg) {
		vs, freed, err := buildVolume(ctx, s, cfg, self, alarmByDest, cfg.Volumes[name], refusal, rep.Now, opts)
		if err != nil {
			return Report{}, err
		}
		if err := judge.apply(ctx, &vs, freed); err != nil {
			return Report{}, fmt.Errorf("check state of the destinations of %q: %w", name, err)
		}
		rep.Volumes = append(rep.Volumes, vs)
	}
	return rep, nil
}

// configDrift reads the standing config-drift latch the agent maintains
// (F9), or nil when the running config still matches the file on disk. It
// is read from the index rather than recomputed here because only the agent
// knows which bytes it actually loaded — an introspection command hashing
// the file itself could only ever compare it against itself.
func configDrift(ctx context.Context, s *store.Store, now time.Time) (*ConfigDrift, error) {
	d, err := s.GetConfigDrift(ctx)
	if store.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up config drift: %w", err)
	}
	return &ConfigDrift{
		Path:        d.Path,
		PendingKeys: d.PendingKeys,
		ApplyError:  d.ApplyError,
		Since:       now.Sub(time.Unix(0, d.RaisedAtNs)),
	}, nil
}

// indexAlarms keys the active alarms by destination name for O(1) lookup
// per target. Alarms latch per destination, not per volume, so one entry
// applies to every volume that names the destination.
func indexAlarms(alarms []store.DestinationAlarm) map[string]store.DestinationAlarm {
	out := make(map[string]store.DestinationAlarm, len(alarms))
	for _, a := range alarms {
		out[a.Destination] = a
	}
	return out
}

// sortedVolumeNames returns the config's volume names in deterministic
// order so the report (and the CLI grid) is stable across runs.
func sortedVolumeNames(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.Volumes))
	for name := range cfg.Volumes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// buildVolume assembles one volume's status. A volume with no index row
// (declared but never indexed) still lists its planned targets so the
// grid shows the configured coverage rather than a blank line.
func buildVolume(ctx context.Context, s *store.Store, cfg *config.Config, self store.Node, alarmByDest map[string]store.DestinationAlarm, vol *config.Volume, refusal offload.KeyRefusal, now time.Time, opts Options) (VolumeStatus, freedFiles, error) {
	vs := VolumeStatus{Name: vol.Name, Path: vol.Path}
	// Applicable reflects the config policy, so a never-indexed volume still
	// reports "has a policy".
	vs.Offload.Applicable = len(vol.OffloadRequires) > 0
	_, statErr := os.Stat(vol.Path)
	vs.FolderMissing = errors.Is(statErr, fs.ErrNotExist)
	dbVol, err := s.GetVolumeByName(ctx, vol.Name)
	if store.IsNotFound(err) {
		vs.Targets, err = buildTargets(ctx, s, cfg, alarmByDest, vol, nil, now)
		return vs, freedFiles{}, err
	}
	if err != nil {
		return VolumeStatus{}, freedFiles{}, fmt.Errorf("look up volume %q: %w", vol.Name, err)
	}
	vs.Indexed = true
	vs.LastIndexAgo, err = lastIndexAge(ctx, s, dbVol.ID, now)
	if err != nil {
		return VolumeStatus{}, freedFiles{}, err
	}
	markerErr := volmark.Validate(vol.Path, vol.Name)
	vs.MarkerMissing = vs.LastIndexAgo != nil && errors.Is(markerErr, volmark.ErrMissing)
	if mismatch, ok := errors.AsType[*volmark.ErrMismatch](markerErr); ok {
		vs.MarkerVolume = mismatch.Found
	}
	ev, err := readFleetEvidence(ctx, s, dbVol.ID, self.ID)
	if err != nil {
		return VolumeStatus{}, freedFiles{}, err
	}
	if vs.Offload, err = offloadTally(ctx, s, cfg, vol, dbVol.ID, refusal, opts); err != nil {
		return VolumeStatus{}, freedFiles{}, err
	}
	in := &indexedVolume{id: dbVol.ID, selfID: self.ID, selfMax: ev.selfOriginMax(self.ID), offload: vs.Offload}
	if vs.Targets, err = buildTargets(ctx, s, cfg, alarmByDest, vol, in, now); err != nil {
		return VolumeStatus{}, freedFiles{}, err
	}
	// The fleet rows are built from the targets, so the places the config
	// declares carry the freshness the grid already read rather than
	// re-querying it (#187).
	if vs.Fleet, err = buildFleet(ctx, s, cfg, vol, dbVol.ID, ev, vs.Targets, now); err != nil {
		return VolumeStatus{}, freedFiles{}, err
	}
	return vs, freedFiles{volumeID: dbVol.ID, any: ev.anyOffloaded}, nil
}

func offloadTally(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume, volID int64, refusal offload.KeyRefusal, opts Options) (OffloadReadiness, error) {
	applicable := len(vol.OffloadRequires) > 0
	if opts.KnownTallies != nil {
		if known, ok := opts.KnownTallies[vol.Name]; ok {
			return known, nil
		}
		return OffloadReadiness{Applicable: applicable, Pending: applicable}, nil
	}
	r, err := offload.Readiness(ctx, s, offload.ReadinessOptions{
		VolumeID:       volID,
		Require:        vol.OffloadRequires,
		RequireDests:   cfg.Destinations,
		Nodes:          cfg.Nodes,
		KeyRefusal:     refusal,
		MaxEvidenceAge: vol.OffloadMaxEvidenceAge,
	})
	if err != nil {
		return OffloadReadiness{}, fmt.Errorf("offload readiness for %q: %w", vol.Name, err)
	}
	return OffloadReadiness{
		Applicable:       r.Applicable,
		OffloadableFiles: r.OffloadableFiles,
		OffloadableBytes: r.OffloadableBytes,
		PresentFiles:     r.PresentFiles,
		PresentBytes:     r.PresentBytes,
		RefusedFiles:     r.RefusedFiles,
	}, nil
}

type indexedVolume struct {
	id      int64
	selfID  int64
	selfMax int64
	offload OffloadReadiness
}

// buildTargets builds a TargetStatus for every target in the union of the
// volume's sync_to and offload_requires, sync targets first in config
// order then relayed offload targets, deduplicated. in is nil for a volume
// that was never indexed.
func buildTargets(ctx context.Context, s *store.Store, cfg *config.Config, alarmByDest map[string]store.DestinationAlarm, vol *config.Volume, in *indexedVolume, now time.Time) ([]TargetStatus, error) {
	var out []TargetStatus
	for _, name := range orderedTargets(vol) {
		ts, err := buildTarget(ctx, s, cfg, alarmByDest, vol, name, in, now)
		if err != nil {
			return nil, err
		}
		out = append(out, ts)
	}
	return out, nil
}

// orderedTargets returns the union of sync_to and offload_requires,
// sync_to first in declared order, then required targets not already
// listed, deduplicated.
func orderedTargets(vol *config.Volume) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, group := range [][]string{vol.SyncTo, vol.OffloadRequires} {
		for _, name := range group {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

// buildTarget assembles one (volume × target) cell: coverage freshness,
// standing state, and durability.
func buildTarget(ctx context.Context, s *store.Store, cfg *config.Config, alarmByDest map[string]store.DestinationAlarm, vol *config.Volume, name string, in *indexedVolume, now time.Time) (TargetStatus, error) {
	ts := TargetStatus{
		Name:       name,
		Kind:       targetKind(cfg, name),
		SyncTarget: contains(vol.SyncTo, name),
		Required:   contains(vol.OffloadRequires, name),
		Cadence:    vol.SyncEvery,
	}
	var lastSync, lastTerminal *store.Run
	if in != nil {
		var err error
		if lastSync, err = latestSuccessfulSync(ctx, s, in.id, name, ts.Kind); err != nil {
			return TargetStatus{}, err
		}
		if ts.LastSyncAgo, err = coverageAge(ctx, s, ts, lastSync, now); err != nil {
			return TargetStatus{}, err
		}
		if lastTerminal, err = latestTerminalSync(ctx, s, in.id, name, ts.Kind); err != nil {
			return TargetStatus{}, err
		}
		if lastTerminal != nil {
			ts.LastOutcome = lastTerminal.Status
		}
	}
	if alarm, ok := alarmByDest[name]; ok {
		ts.Standing = StandingAlarm
		ts.StandingDetail = alarm.Detail
	} else {
		ts.Standing = classifyStanding(lastTerminal, lastSync != nil)
	}
	ts.SyncLevel = syncLevel(ts, lastTerminal)
	if in != nil {
		dur, err := buildDurability(ctx, s, *in, vol, name, ts.Kind, now)
		if err != nil {
			return TargetStatus{}, err
		}
		ts.Durability = dur
	}
	return ts, nil
}

// classifyStanding derives the standing state from the pair's latest
// terminal sync run. A refusal that regressed from a prior success is a
// broken destination (red); a bootstrap-style refusal on a pair that has
// never succeeded is a fresh destination awaiting one-time `--init` (amber).
func classifyStanding(lastTerminal *store.Run, hadSuccess bool) Standing {
	if lastTerminal == nil || lastTerminal.Status != store.RunStatusRefused {
		return StandingNone
	}
	if !hadSuccess && isBootstrapRefusal(lastTerminal.Error) {
		return StandingNeedsBootstrap
	}
	return StandingRefused
}

// isBootstrapRefusal reports whether a refused run's error is a first-use
// bootstrap refusal (a missing destination marker or an unconnected kopia
// repository), both of which tell the operator to "re-run with --init".
// The layout guard and the init-over-a-different-volume refusal carry no
// "--init" hint, so they stay classified as plain refusals.
func isBootstrapRefusal(errVal sql.NullString) bool {
	return errVal.Valid && strings.Contains(errVal.String, "--init")
}

// syncLevel scores the coverage dimension: standing states first, then the
// latest terminal outcome (a failed run is red, a partial run at least
// amber — both are more recent than any success, so they must not be
// masked by freshness), then freshness relative to the pair's own cadence.
// A relayed target (not pushed to by this node) has no coverage dimension —
// its safety is entirely its durability — so it reads neutral.
func syncLevel(ts TargetStatus, lastTerminal *store.Run) Level {
	switch ts.Standing {
	case StandingAlarm, StandingRefused:
		return LevelCritical
	case StandingNeedsBootstrap:
		return LevelWarn
	}
	if lastTerminal != nil {
		switch lastTerminal.Status {
		case store.RunStatusFailed:
			return LevelCritical
		case store.RunStatusPartial:
			return LevelWarn
		}
	}
	if !ts.SyncTarget {
		return LevelNeutral
	}
	if ts.LastSyncAgo == nil {
		return LevelWarn
	}
	return cadenceLevel(*ts.LastSyncAgo, ts.Cadence)
}

// cadenceLevel colours a successful sync's age against the pair's cadence:
// within cadence is green, up to lateFactor cadences amber, beyond red. A
// zero cadence (no scheduled sync) cannot be late, so any success is green.
func cadenceLevel(age, cadence time.Duration) Level {
	if cadence <= 0 {
		return LevelOK
	}
	switch {
	case age <= cadence:
		return LevelOK
	case age <= lateFactor*cadence:
		return LevelWarn
	default:
		return LevelCritical
	}
}
