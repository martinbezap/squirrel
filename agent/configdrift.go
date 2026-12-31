package agent

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// DefaultConfigCheckInterval is how often the agent re-hashes its config
// file to notice that the operator edited it (#191, F9). A minute is far
// inside any realistic "edit the file, mean to restart, get distracted"
// window and costs one small-file read and hash per tick, so the cadence
// needs no user-visible knob — an operator has nothing to gain by tuning
// it, and Config.ConfigCheckEvery already lets a test pin it.
const DefaultConfigCheckInterval = time.Minute

// configMonitor keeps the running agent and the config file on disk together.
// On a cadence it compares the BLAKE3 of the file's bytes against the digest
// of the bytes the agent is running, reloads what it can, and latches what is
// left so every squirrel surface renders it (ux-principle 4's latch shape, the
// one `verify` alarms already use).
//
// Content, not mtime: a rewrite producing identical bytes — a `touch`, an
// editor saving an unmodified buffer, a configuration-management tool
// re-rendering the same template — leaves the digest unchanged and does
// nothing at all.
//
// The reload is automatic and needs no trigger, because a routine action
// that must be typed by hand is a design bug (ux-principle 1) and a
// `squirrel agent reload` command would be exactly the third kind of
// command principle 2 rules out — neither a change nor a question, but a
// chore the agent should have done. A file that no longer loads leaves the
// agent on the last configuration it knows works, and the latch says why.
//
// The latch holds two facts, both worked out at every check: which settings of
// the last file that loaded differ from the ones the process started with, and
// why the file on disk does not load.
type configMonitor struct {
	store  *store.Store
	logger *slog.Logger
	path   string
	every  time.Duration
	reload *reloader
	// disk is the digest of the file as last read, and broken why those bytes
	// were refused, empty when the agent is running them.
	disk   []byte
	broken string
	// written is what the latch was last written as with success, the zero
	// state for no latch. It is nil while a previous process's latch may stand.
	written *store.ConfigDriftState
}

// newConfigMonitor builds the monitor for a server, or returns nil for one
// that cannot reload: an embedder or a test constructing agent.Config by hand.
func newConfigMonitor(srv *Server) *configMonitor {
	if !srv.reloadable() {
		return nil
	}
	every := srv.cfg.ConfigCheckEvery
	if every <= 0 {
		every = DefaultConfigCheckInterval
	}
	return &configMonitor{
		store:  srv.store,
		logger: srv.cfg.Logger,
		path:   srv.cfg.ConfigPath,
		every:  every,
		reload: &reloader{live: srv.cfg.Live, booted: srv.cfg.Live.Get()},
		disk:   srv.cfg.ConfigDigest,
	}
}

// run clears the latch a previous agent process left standing — this one has
// just loaded the file on disk, so the restart it asked for has happened — and
// then re-checks on the cadence until ctx is cancelled.
func (m *configMonitor) run(ctx context.Context) {
	m.settle(ctx)
	t := time.NewTicker(m.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.check(ctx)
		}
	}
}

func (m *configMonitor) check(ctx context.Context) {
	m.read(ctx)
	m.settle(ctx)
}

// read adopts the file on disk where it differs from what the agent is running.
// A read failure answers neither "changed" nor "unchanged" — an editor writing
// via a rename makes the file briefly absent — so the last answers stand until
// a tick reads a settled file.
func (m *configMonitor) read(ctx context.Context) {
	disk, err := config.FileDigest(m.path)
	if err != nil {
		m.logger.Warn("config drift check failed",
			"config", m.path, "err", err.Error())
		return
	}
	m.disk = disk
	if bytes.Equal(disk, m.reload.live.Get().Digest) {
		m.broken = ""
		return
	}
	res, err := m.reload.apply(m.path)
	if err != nil {
		m.logger.Error("config reload refused", "config", m.path, "err", err.Error())
		m.broken = err.Error()
		return
	}
	m.broken = ""
	m.logger.Info("config reloaded", "config", m.path,
		"applied", res.applied, "pending", res.pending)
	m.record(ctx, res)
}

// record writes the audit run for one applied reload — the agent changed its
// own operating configuration, and automatic work is never invisible
// (ux-principle 5). An edit that changes no setting writes none, so that a
// comment leaves no run in a trail that is never pruned.
func (m *configMonitor) record(ctx context.Context, res reloadResult) {
	if len(res.applied) == 0 && len(res.pending) == 0 {
		return
	}
	if _, err := m.store.RecordConfigReload(ctx, m.path, res.applied, res.pending); err != nil {
		m.logger.Error("config reload record failed",
			"config", m.path, "err", err.Error())
	}
}

// finding is what the latch should hold now, the zero state for no latch.
func (m *configMonitor) finding() store.ConfigDriftState {
	running := m.reload.live.Get()
	pending := restartChanges(m.reload.booted, running)
	if len(pending) == 0 && m.broken == "" {
		return store.ConfigDriftState{}
	}
	return store.ConfigDriftState{
		Path: m.path, Loaded: running.Digest, Disk: m.disk,
		PendingKeys: pending, ApplyError: m.broken,
	}
}

// settle brings the latch in line with the finding. A write that fails leaves
// written behind, so the next check writes again.
func (m *configMonitor) settle(ctx context.Context) {
	if m.written == nil && !m.clear(ctx, store.ConfigDriftClearedByRestart) {
		return
	}
	want := m.finding()
	switch {
	case sameDriftState(*m.written, want):
	case want.Path != "":
		m.raise(ctx, want)
	case bytes.Equal(m.written.Loaded, m.reload.live.Get().Digest):
		m.clear(ctx, store.ConfigDriftClearedByRevert)
	default:
		m.clear(ctx, store.ConfigDriftClearedByReload)
	}
}

func (m *configMonitor) raise(ctx context.Context, want store.ConfigDriftState) {
	if _, err := m.store.RaiseConfigDrift(ctx, want); err != nil {
		m.logger.Error("config drift raise failed",
			"config", m.path, "err", err.Error())
		return
	}
	m.written = &want
	m.logger.Warn(store.ConfigDriftMessageFor(want.PendingKeys, want.ApplyError), "config", m.path)
}

// clear drops a standing latch and reports whether the write succeeded.
func (m *configMonitor) clear(ctx context.Context, reason string) bool {
	cleared, err := m.store.ClearConfigDrift(ctx, reason)
	if err != nil {
		m.logger.Error("config drift clear failed",
			"config", m.path, "err", err.Error())
		return false
	}
	m.written = &store.ConfigDriftState{}
	if cleared {
		m.logger.Info("config drift cleared", "config", m.path, "reason", reason)
	}
	return true
}

// sameDriftState reports whether two findings say the same thing, so an
// unchanged one is not rewritten on every tick.
func sameDriftState(a, b store.ConfigDriftState) bool {
	return a.Path == b.Path &&
		bytes.Equal(a.Loaded, b.Loaded) &&
		bytes.Equal(a.Disk, b.Disk) &&
		a.ApplyError == b.ApplyError &&
		slices.Equal(a.PendingKeys, b.PendingKeys)
}
