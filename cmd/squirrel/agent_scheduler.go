package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// buildSchedulerSyncRunner returns the closure the agent's cadence
// scheduler invokes when it kicks a (volume, destination) sync. It resolves
// the destination/node by name against the configuration in force at the
// moment of the kick — the same config the CLI's `squirrel sync` would use
// — and delegates to sync.RunPair so the two surfaces share one code path.
//
// Reading the config per kick rather than capturing it is what makes a
// destination added while the agent runs actually syncable: the scheduler
// hands over a name, and this resolves it against whatever the agent is
// running now.
func buildSchedulerSyncRunner(live *config.Live, s *store.Store) agent.SyncRunner {
	return func(ctx context.Context, vol *config.Volume, destName string) agent.SyncRunReport {
		cfg := live.Get()
		pair, err := schedulerPairFor(cfg, vol, destName)
		if err != nil {
			return agent.SyncRunReport{Err: err}
		}
		// Snapshot-on-sync fires on each node's scheduled syncs too (#75):
		// this is the operating cadence the catalog churns on.
		opts := sync.Options{Snapshot: sync.NewSnapshotter(s, snapshotConfig(cfg, s.Path()))}
		rep, runErr := runPairAfterIndex(ctx, s, pair, opts)
		return agent.SyncRunReport{
			RunID:      rep.RunID,
			Status:     rep.Status,
			Err:        runErr,
			Conflicts:  len(rep.NodeConflicts),
			Fetched:    len(rep.Fetch.Taken) + len(rep.Fetch.Replaced),
			Removed:    len(rep.Fetch.Removed),
			Deleted:    len(rep.Deletions.Sent),
			Incomplete: rep.WhyPartial(),

			LossWarning: rep.LossWarning,
			Warnings:    rep.Warnings,
		}
	}
}

// indexWait is how long a scheduled sync waits for a running index of its
// folder. A sync that fetched lists its files that way while another sync of the
// folder may be about to start.
const indexWait = time.Minute

func runPairAfterIndex(ctx context.Context, s *store.Store, pair sync.Pair, opts sync.Options) (sync.Report, error) {
	for end := time.Now().Add(indexWait); ; {
		rep, err := sync.RunPair(ctx, s, pair, opts)
		if !errors.Is(err, sync.ErrIndexRunning) || time.Now().After(end) {
			return rep, err
		}
		select {
		case <-ctx.Done():
			return rep, err
		case <-time.After(time.Second):
		}
	}
}

func schedulerPairFor(cfg *config.Config, vol *config.Volume, destName string) (sync.Pair, error) {
	if d, ok := cfg.Destinations[destName]; ok {
		return sync.Pair{Volume: vol, Destination: d}, nil
	}
	if n, ok := cfg.Nodes[destName]; ok {
		return sync.Pair{Volume: vol, Node: n}, nil
	}
	return sync.Pair{}, fmt.Errorf("destination %q is not declared in config", destName)
}

// buildSchedulerVerifyRunner returns the closure the scheduler invokes to
// verify one destination or machine (F32). It runs the same pass as
// `squirrel verify <name>`, recording its own kind='audit' run — so
// the two surfaces share one code path. The scheduler only calls it for
// names that carry a resolved verify cadence, so a config with none
// never reaches it.
func buildSchedulerVerifyRunner(live *config.Live, s *store.Store) agent.VerifyRunner {
	return func(ctx context.Context, destName string) agent.VerifyRunReport {
		cfg := live.Get()
		if cfg.Destinations[destName] == nil && cfg.Nodes[destName] == nil {
			return agent.VerifyRunReport{Status: store.RunStatusFailed, Err: fmt.Errorf("destination %q is not declared in config", destName)}
		}
		rep, err := verifyByName(ctx, s, cfg, destName)
		return agent.VerifyRunReport{RunID: rep.RunID, Status: verifyRunStatus(rep, err), Err: err}
	}
}

// verifyRunStatus maps a VerifyRemote outcome to the status the scheduler
// logs, matching sync.recordVerifyOutcome. An empty string means "nothing
// checked", with no run written or one that only looked for lost copies; the
// scheduler renders it as a no-op.
func verifyRunStatus(rep sync.RemoteVerifyReport, err error) string {
	switch {
	case err != nil:
		return store.RunStatusFailed
	case rep.RunID == 0 || rep.PathsLost > 0:
		return ""
	case !rep.Clean():
		return store.RunStatusPartial
	default:
		return store.RunStatusSuccess
	}
}

// buildSchedulerDurabilityPuller returns the closure the scheduler invokes to
// pull one peer's durability vectors for a volume (F33). It runs
// sync.PullDurability — the same metadata-only merge as the post-sync
// pull — and wraps it in a kind='audit' run so the refresh appears in
// `squirrel runs`.
func buildSchedulerDurabilityPuller(live *config.Live, s *store.Store) agent.DurabilityPuller {
	return func(ctx context.Context, vol *config.Volume, peerName string) agent.DurabilityPullReport {
		node, ok := live.Get().Nodes[peerName]
		if !ok {
			return agent.DurabilityPullReport{Status: store.RunStatusFailed, Err: fmt.Errorf("node %q is not declared in config", peerName)}
		}
		runID, err := s.BeginDurabilityPullRun(ctx)
		if err != nil {
			return agent.DurabilityPullReport{Status: store.RunStatusFailed, Err: err}
		}
		rep, pullErr := sync.PullDurability(ctx, s, vol, node)
		return finishDurabilityPullRun(ctx, s, runID, vol.Name, peerName, rep, pullErr)
	}
}

// finishDurabilityPullRun records the pull's 'pull-durability' audit note and
// finishes its run, then returns the scheduler-facing report. A refused
// rewind lands as 'partial' (surfaced, but never applied — the agent does not
// escalate); a transport/merge failure as 'failed'. The pull error and any
// bookkeeping errors (audit-note append, run finish) are joined so a failure
// to record or finish the run — which would otherwise strand a 'running' row
// — always reaches the scheduler's error log rather than hiding behind an
// already-set pull error.
func finishDurabilityPullRun(ctx context.Context, s *store.Store, runID int64, volume, peer string, rep sync.DurabilityPullReport, pullErr error) agent.DurabilityPullReport {
	status, errMsg := durabilityPullStatus(rep, pullErr)
	note := fmt.Sprintf("volume=%s peer=%s fetched=%d applied=%d rewinds=%d",
		volume, peer, rep.Fetched, rep.Applied, len(rep.Rewinds))
	auditErr := s.AppendRunAudit(ctx, store.RunAuditEntry{RunID: runID, Transition: store.TransitionPullDurability, Note: note})
	// Applied is both counts: a pull that merged no durability rows changed
	// nothing locally, so it folds out of the steady-state noise (#182).
	finErr := s.FinishRunChanged(ctx, runID, status, errMsg, int64(rep.Applied), int64(rep.Applied))
	return agent.DurabilityPullReport{
		RunID:   runID,
		Status:  status,
		Err:     errors.Join(pullErr, auditErr, finErr),
		Fetched: rep.Fetched, Applied: rep.Applied, Rewinds: len(rep.Rewinds),
	}
}

// durabilityPullStatus maps a pull outcome to (run status, run error
// message). Refused rewinds are the designed safe behaviour, not a failure,
// but are surfaced as 'partial' so they don't hide behind a green 'success'.
func durabilityPullStatus(rep sync.DurabilityPullReport, pullErr error) (string, string) {
	switch {
	case pullErr != nil:
		return store.RunStatusFailed, pullErr.Error()
	case len(rep.Rewinds) > 0:
		return store.RunStatusPartial, fmt.Sprintf("%d component(s) refused as rewinds (not applied — the agent does not escalate)", len(rep.Rewinds))
	default:
		return store.RunStatusSuccess, ""
	}
}
