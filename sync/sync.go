package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/runevents"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// HistoryDirName is the directory at a mirror destination, per volume, where
// a push moves whatever it is about to overwrite, to preserve destination
// immutability. The dotfile prefix keeps it out of casual browsing without
// hiding it from `ls -a`.
const HistoryDirName = ".squirrel-history"

// ConflictsDirName is the agent-side equivalent of HistoryDirName for
// node syncs: when a peer-sync diff produces a `conflict` disposition,
// the receiver moves the losing version under
// .squirrel-conflicts/run-<id>/<path> and seeds an index row there.
// Mirrors agent.ConflictsDirName; duplicated rather than imported so
// non-sync packages (the CLI's `runs` listing, mainly) don't pull in
// the agent transitively.
const ConflictsDirName = ".squirrel-conflicts"

// RestoreHistoryDirName is the local-side counterpart of
// HistoryDirName: a restore running in-place against a populated vol.Path
// moves each file it replaces to
// <vol.Path>/<RestoreHistoryDirName>/run-<id>/ first.
const RestoreHistoryDirName = ".squirrel-restore-history"

// IndexDirName is the per-volume directory at the destination where the
// cloud ride-along (#75) lands index snapshots: one VACUUM INTO copy of
// the global index.db per successful sync, under
// <dest.root>/<volume>/.squirrel-index/. Like the other reserved
// directories it is filtered out of the data transfer (sync and restore)
// and from peer-sync so a snapshot is never mistaken for user content.
const IndexDirName = ".squirrel-index"

// StagingDirName is the per-volume directory at a native destination that
// holds in-flight writes: <dest.root>/<volume>/.squirrel-staging/
// run-<id>/<key>. A mirror version or a content artifact is staged there,
// hashed while it streams, and renamed onto its name once confirmed — a
// mirror version once its predecessor is in history. Like the other
// reserved directories it never travels as user content.
const StagingDirName = ".squirrel-staging"

// ErrRefused marks a preflight safety refusal: a gate that declined to
// proceed before any transfer began — a missing or mismatched
// .squirrel-volume marker, a kopia connect that found no repository
// without --init, or a layout guard protecting a destination whose
// recorded history belongs to a different layout. Gates wrap it into their
// error with %w so the run-finalising path records store.RunStatusRefused
// rather than RunStatusFailed: a refusal is a standing "won't do this"
// condition, not a mid-flight failure, and the audit trail keeps the two
// distinct (#157, F26).
var ErrRefused = errors.New("refused")

// terminalStatus resolves a run's terminal status from the derived status
// and the operation error. A preflight refusal (errors.Is(err,
// ErrRefused)) overrides to 'refused', and a failure under a cancelled ctx to
// 'aborted'; every other outcome keeps the derived status.
func terminalStatus(ctx context.Context, status string, runErr error) string {
	if runErr != nil && errors.Is(runErr, ErrRefused) {
		return store.RunStatusRefused
	}
	if runErr != nil && ctx.Err() != nil {
		return store.RunStatusAborted
	}
	return status
}

// Options shapes one push.
type Options struct {
	// DryRun previews the push: nothing is transferred and no runs row is
	// written (the prerequisite check still happens).
	DryRun bool
	// Init authorises the writing of a fresh .squirrel-volume marker
	// when the destination's per-volume directory does not yet carry
	// one. Without Init, a missing marker is refused — the directory
	// might be a typo or an unrelated tree, and squirrel insists on
	// explicit consent before claiming it. Mismatching markers are
	// always refused regardless of Init.
	Init bool
	// OnRunID, if non-nil, is invoked once the runs row has been
	// allocated. Desktop callers use it to bridge the
	// "started a goroutine, want a runID" gap without polling. Not
	// invoked in DryRun mode (no row is written).
	OnRunID func(runID int64)
	// Progress, if non-nil, receives in-flight progress events from a mirror
	// or peer push. The callback is invoked synchronously while the push
	// waits for it; callers must keep it cheap (non-blocking channel send is
	// the canonical shape). nil means no-op.
	Progress func(runevents.Progress)
	// Snapshot, if non-nil, drives the snapshot-on-sync feature (#75):
	// after a run reaches a terminal success/partial state, a VACUUM INTO
	// snapshot is taken to the local tier and, for destination syncs,
	// ridden along to the destination. nil disables the feature for
	// this run (dry-run, restore, or `[backups] enabled=false`).
	Snapshot *Snapshotter
}

// Report is the outcome of one push or restore. Volume and Destination
// echo the inputs for diagnostic clarity. RunID is the runs.id row that
// was inserted; zero in dry-run mode. Transfer counts what moved.
type Report struct {
	Volume      string
	Destination string
	// Layout is the destination's layout for a push through the shared
	// planner (config.Layout*), so output renderers can tell a native
	// mirror from a packed destination; empty for every other push.
	Layout   string
	RunID    int64
	Transfer TransferResult
	Status   string // success / partial / failed
	// AlreadyCorrect counts the paths the destination already held
	// correctly, so a no-op-because-in-sync is distinguishable from a
	// no-op-because-empty in the summary (transferred=0 alone is
	// ambiguous — friction F7). For peer syncs the handler
	// derives it as present-total minus the paths the sync acted on
	// (the Merkle walk never sends identical folders to /plan, so it
	// cannot be counted from the disposition list alone).
	AlreadyCorrect int64
	// Changed is how many files this run actually wrote at its target —
	// the destination for a push, the local restore tree for a restore —
	// as opposed to the "files covered" counts above, which also include
	// everything already correct. It lands in runs.changed_count so
	// `squirrel runs --changes` and the TUI fold can collapse an in-sync
	// mirror push (#182). Invalid (Valid=false) means the handler has no
	// honest count to report — a kopia snapshot knows only its total file
	// count — and the run keeps the conservative file_count rendering.
	Changed sql.NullInt64
	// Verification is the handler's typed durability report for this
	// push: which comparison backed it, what the tool counted, and —
	// via Verified() — whether that comparison passed in full. Zero for
	// restores and dry runs.
	Verification VerifyResult
	// FinishErr captures a failure to write the runs row's terminal state.
	// It is independent of the transfer's success — the bytes may have transferred
	// correctly but the audit-trail row got stuck in 'running'. Callers
	// should surface this distinctly from Transfer errors.
	FinishErr error
	// InPlace is set on a restore of the whole folder that started writing into
	// the volume's own folder.
	InPlace bool
	// Warnings is a list of non-fatal advisories the CLI should surface.
	// Currently used for "source volume contains a reserved
	// .squirrel-history directory" so the user knows that content was
	// silently filtered from the upload.
	Warnings []string
	// Fingerprints counts the fingerprints recorded for the objects and
	// packs this run landed, which later `squirrel verify` passes compare
	// against. Zero for other layouts; artifacts that landed without one
	// surface in Warnings instead.
	Fingerprints int64
	// PackPreview is populated only by a packed --dry-run push: the
	// pack-side routing of the preview (content that would be bundled into
	// packs, an estimated pack count, and the pack-size band). The
	// object side of the preview rides on Transfer. Zero-valued for every
	// other push.
	PackPreview PackPreview
	// NodeReceiverRunID is set on a successful node-sync handshake and
	// echoed in the CLI output so the operator can join the two halves
	// of one logical sync against the receiver's `squirrel runs`
	// listing. Zero for destination syncs and for runs that failed before
	// /begin returned.
	NodeReceiverRunID int64
	// NodeVerify carries the receiver's verification report after a
	// node sync. Empty for destination syncs.
	NodeVerify syncproto.VerifyResponse
	// NodeConflicts is non-empty when a node sync resolved one or more
	// `conflict` dispositions: paths where the receiver's prior bytes
	// were preserved under .squirrel-conflicts/run-<id>/ while the
	// initiator's bytes landed live. The records carry both the prior
	// and the new BLAKE3 plus the receiver-relative preserved path so
	// the CLI can render a meaningful "review at <path>" pointer.
	NodeConflicts []syncproto.ConflictDetail
	// NodeContested is non-empty when the receiver refused one or more
	// paths with the `contested` disposition: paths frozen by a prior
	// conflict whose divergent re-assertion is declined until an operator
	// resolves it (#158, F27). The initiator's bytes for these paths did
	// NOT land — both existing versions stay preserved on the receiver.
	// Each record carries the frozen winner + preserved-loser digests and
	// the receiver-relative preserved location so the initiator mirrors
	// the freeze into its own contested marker and points the operator at
	// both versions.
	NodeContested []syncproto.ContestedDetail
	// SnapshotErr captures a failure to take the post-sync index
	// snapshot or to ride it along to the destination (#75). It is
	// strictly defense-in-depth: a snapshot failure must not flip a
	// successful sync to failed, so it is surfaced here and logged
	// rather than folded into Status. Nil when no snapshot was attempted
	// (dry-run, disabled, or a run that didn't reach success/partial).
	SnapshotErr error
	// NodePendingWarnings is the receiver's drift-detection advisory
	// from the handshake (#17): one line per audit run on the volume
	// since the last successful sync that flipped content
	// out-of-band. The CLI surfaces them prefixed with "peer reports"
	// so the operator can distinguish source-side warnings from
	// receiver-side ones.
	NodePendingWarnings []string
	// DurabilityPull summarises the automatic post-close durability
	// metadata pull from the peer. Zero-valued for destination syncs and
	// for node syncs that didn't reach a successful close. Refused
	// rewinds are mirrored into Warnings so the CLI surfaces them
	// without special-casing this field.
	DurabilityPull DurabilityPullReport
	// durabilityAdvance is the origin-coordinate snapshot a handler
	// captured from the volume's present set before its transfer.
	// RunPair advances the destination vector to exactly these
	// components after a verified success, so the advance reflects only
	// what the push enumerated — never a live set re-read after the
	// transfer. Handlers that advance the vector themselves (mirror,
	// packed, peer) leave it nil.
	durabilityAdvance []store.OriginComponent
}

// RunPair is the single entry point for one sync invocation. It
// resolves the curated Handler for the pair's target type and runs its
// Push. CLI callers use it directly so the per-Pair printing loop is a
// one-liner. A push that fails before it has a runs row gets a refused one
// (see RecordUnstarted), unless it is a dry run.
//
// A verified successful kopia push advances the destination's durability
// vector here; mirror and packed pushes advance it themselves, and peer
// pushes inside the handshake's close phase.
//
// It holds store.ShareSyncing from before the push records its run until after
// the run is finished, so that status can tell an abandoned run from a working
// one. A push that can't take it runs all the same.
//
// Concurrency: every handler allocates the 'running' kind='sync' row
// via store.BeginSyncRunIfClear, which does the check + insert
// atomically inside a BEGIN IMMEDIATE transaction. Two concurrent
// RunPair calls against the same (volume, target) cannot both win — the
// loser sees the winner's row and returns the "already running"
// diagnostic from alreadyRunningErr. Stale 'running' rows from crashed
// runs keep blocking here until cleared by `squirrel runs fail` (#37).
func RunPair(ctx context.Context, s *store.Store, kopia *Kopia, p Pair, opts Options) (Report, error) {
	if working, err := s.ShareSyncing(); err == nil {
		defer func() { _ = working.Close() }()
	}
	rep, err := pushPair(ctx, s, kopia, p, opts)
	if err != nil && rep.RunID == 0 && !opts.DryRun {
		return RecordUnstarted(ctx, s, p, rep, err)
	}
	return rep, err
}

func pushPair(ctx context.Context, s *store.Store, kopia *Kopia, p Pair, opts Options) (Report, error) {
	rep := Report{Volume: p.Volume.Name, Destination: p.TargetName()}
	if err := gateOnKeyFile(ctx, s, p); err != nil {
		return rep, err
	}
	h, err := HandlerFor(s, kopia, p)
	if err != nil {
		return rep, err
	}
	rep, err = h.Push(ctx, opts)
	if err != nil || opts.DryRun || p.IsNode() || rep.FinishErr != nil ||
		rep.Status != store.RunStatusSuccess || !rep.Verification.Verified() {
		return rep, err
	}
	vol, verr := s.GetVolumeByName(ctx, rep.Volume)
	if verr != nil {
		return rep, fmt.Errorf("advance durability vector: resolve volume %q: %w", rep.Volume, verr)
	}
	// A failed advance surfaces as the command's error even though the
	// runs row already closed as success: the bytes are on the
	// destination, and the next verified push re-advances cheaply. The
	// advance reflects the snapshot the handler captured before its
	// transfer, tagged with the verification method that backed it.
	if aerr := s.AdvanceDestinationVectorTo(ctx, vol.ID, p.TargetName(), rep.Verification.Method, rep.durabilityAdvance); aerr != nil {
		return rep, fmt.Errorf("advance durability vector for %s → %s: %w", rep.Volume, p.TargetName(), aerr)
	}
	return rep, nil
}

// alreadyRunningErr formats the diagnostic returned when a sync is
// refused because another run of the same (volume, target) is still in
// flight. Centralised so every push surfaces identical wording.
func alreadyRunningErr(volName, target string, blocker *store.Run) error {
	return fmt.Errorf("sync of %s → %s %w (run=%d, started %s); if its process is gone, run `squirrel runs fail %d`",
		volName, target, errAlreadyRunning, blocker.ID,
		time.Unix(0, blocker.StartedAtNs).UTC().Format(time.RFC3339), blocker.ID)
}

// captureDurabilityAdvance snapshots the volume's present-set origin
// maxima before a transfer begins. RunPair advances the destination
// vector to exactly this snapshot on a verified success, so the advance
// covers only content the push enumerated — the cross-kind run guard
// keeps an index from committing new present rows during the push, and
// pinning to the snapshot keeps even an out-of-band write from being
// folded into the advance.
func captureDurabilityAdvance(ctx context.Context, s *store.Store, volumeID int64) ([]store.OriginComponent, error) {
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return nil, fmt.Errorf("capture durability advance: self node: %w", err)
	}
	components, err := s.PresentOriginMaxima(ctx, volumeID, self.ID)
	if err != nil {
		return nil, fmt.Errorf("capture durability advance: %w", err)
	}
	return components, nil
}

// recordSyncRefusal mints a terminal kind='sync' run in the 'refused'
// state for a push stopped before the transfer began, so
// the refusal is visible in `squirrel runs` and the TUI instead of living
// only in the returned error (#157, F26). The run is allocated ungated
// (BeginRefusedSyncRun, not the concurrency gate) — a refusal transfers nothing and
// need not contend with an in-flight sync — and finished immediately with
// refErr as the row's error. refErr is returned unchanged so callers
// surface the same message; a failure to even record the refusal is folded
// into the returned error rather than masking the original refusal.
func recordSyncRefusal(ctx context.Context, s *store.Store, spec store.SyncRunSpec, rep *Report, refErr error) (Report, error) {
	id, err := s.BeginRefusedSyncRun(ctx, spec)
	if err != nil {
		return *rep, fmt.Errorf("%w (also failed to record the refusal as a run: %w)", refErr, err)
	}
	rep.RunID = id
	rep.Status = store.RunStatusRefused
	if ferr := s.FinishRun(ctx, id, store.RunStatusRefused, refErr.Error(), 0); ferr != nil {
		rep.FinishErr = ferr
	}
	return *rep, refErr
}

// beginSyncRunGuarded is the sync-allocator every push shares. It honours dry-run (returns 0 with no DB write) and delegates
// to store.BeginSyncRunIfClear for the atomic gate. A blocked attempt
// is rendered via alreadyRunningErr using the supplied volume name —
// the caller knows it, the store row only carries the destination
// string.
func beginSyncRunGuarded(ctx context.Context, s *store.Store, dryRun bool, spec store.SyncRunSpec, volName string) (int64, error) {
	if dryRun {
		return 0, nil
	}
	id, blocker, err := s.BeginSyncRunIfClear(ctx, spec)
	if err != nil {
		return 0, fmt.Errorf("begin sync run: %w", err)
	}
	if blocker != nil {
		return 0, alreadyRunningErr(volName, spec.Destination, blocker)
	}
	return id, nil
}

// requireIndexedVolume looks up the volume row by name and ensures at
// least one success-or-partial index run exists for it. Sync of an
// unindexed volume is refused: without an index, we have no record of
// what should be at the destination after the run.
//
// The DB row's recorded path must equal the config-declared path. A
// handler enumerates the config path's tree while the durability advance
// covers the rows the DB volume holds; if the two paths disagree (a stale
// volumes.path) the push would claim durability for one tree while
// transferring another. Offload and restore already make this
// cross-check; the push handlers share it through this gate.
func requireIndexedVolume(ctx context.Context, s *store.Store, vol *config.Volume) (int64, error) {
	v, err := s.GetVolumeByName(ctx, vol.Name)
	if err != nil {
		if store.IsNotFound(err) {
			return 0, fmt.Errorf("volume %q has never been indexed — run `squirrel index %s` first", vol.Name, vol.Name)
		}
		return 0, fmt.Errorf("lookup volume %q: %w", vol.Name, err)
	}
	if v.Path != vol.Path {
		return 0, volmark.MovedError(vol.Name, v.Path, vol.Path)
	}
	if _, err := s.LatestSuccessfulIndexRun(ctx, v.ID); err != nil {
		if store.IsNotFound(err) {
			return 0, fmt.Errorf("volume %q has no successful index run — run `squirrel index %s` first", vol.Name, vol.Name)
		}
		return 0, fmt.Errorf("lookup latest index run: %w", err)
	}
	return v.ID, nil
}

// beginRestoreRun inserts a kind='restore' runs row, unless dryRun is
// set in which case it returns (0, nil) and no row is written. Restore is not gated
// against concurrency the way sync is — the destination is the read side
// here, and parallel restores into separate ToPath targets are a
// legitimate workflow.
func beginRestoreRun(ctx context.Context, s *store.Store, dryRun bool, volID int64, from string, newHere bool) (int64, error) {
	if dryRun {
		return 0, nil
	}
	id, err := s.BeginRestoreRun(ctx, volID, from, newHere)
	if err != nil {
		return 0, fmt.Errorf("begin restore run: %w", err)
	}
	return id, nil
}

// finishRun writes a restore's terminal state. A FinishRun failure would
// otherwise leave the run row stuck in 'running' and only surface during the
// next `squirrel runs` listing; recording it on rep.FinishErr lets the CLI
// surface it next to the restore's outcome on this very run.
func finishRun(ctx context.Context, s *store.Store, dryRun bool, runID int64, rep *Report) {
	rep.Status = deriveStatus(rep.Transfer)
	// The files found already correct at the target, which the summary
	// reports beside the ones written (F7).
	rep.AlreadyCorrect = rep.Transfer.Checked
	// The files written are what this run actually changed — the number the
	// no-op fold keys on (#182).
	rep.Changed = knownChanged(rep.Transfer.Transferred)
	if dryRun || runID == 0 {
		return
	}
	errMsg := ""
	if rep.Status == store.RunStatusFailed && len(rep.Transfer.FailedFiles) > 0 {
		errMsg = rep.Transfer.FailedFiles[0].Message
	}
	fileCount := rep.Transfer.Transferred + rep.Transfer.Checked
	if err := finishRunRow(ctx, s, runID, rep.Status, errMsg, fileCount, rep.Changed); err != nil {
		rep.FinishErr = err
	}
}

// knownChanged wraps a driver's changed-file count for Report.Changed.
// Handlers that cannot report one leave the field zero-valued, which
// records runs.changed_count as NULL ("unknown") rather than a false zero.
func knownChanged(n int64) sql.NullInt64 {
	return sql.NullInt64{Int64: n, Valid: true}
}

// finishRunRow writes a run's terminal state through the changed-count-aware
// store call when the driver reported one, and through the plain FinishRun
// (leaving runs.changed_count NULL) when it did not. Shared by restores and
// the curated handlers so both make the same choice.
func finishRunRow(ctx context.Context, s *store.Store, runID int64, status, errMsg string, fileCount int64, changed sql.NullInt64) error {
	if changed.Valid {
		return s.FinishRunChanged(ctx, runID, status, errMsg, fileCount, changed.Int64)
	}
	return s.FinishRun(ctx, runID, status, errMsg, fileCount)
}

// historyDirInSourceWarning returns a one-line advisory when the source
// volume already contains a literal .squirrel-history or .squirrel-staging
// directory. A push leaves them out so they can't pollute the destination
// tree, but the user should know that some local content
// is being silently skipped under a reserved name. A staging directory with
// nothing but what the agent is receiving is squirrel's own.
func historyDirInSourceWarning(vol *config.Volume) string {
	for _, dir := range []string{HistoryDirName, StagingDirName} {
		path := filepath.Join(vol.Path, dir)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if dir == StagingDirName && holdsOnlyIncoming(path) {
			continue
		}
		return fmt.Sprintf("volume %q contains a reserved %s/ directory in its source tree — its contents will not be uploaded; rename or move the directory if you want it synced",
			vol.Name, dir)
	}
	return ""
}

func holdsOnlyIncoming(staging string) bool {
	entries, err := os.ReadDir(staging)
	return err == nil && !slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		_, incoming := index.IncomingRunID(e.Name())
		return !incoming || !e.IsDir()
	})
}

// firstLocalVolumeEntry returns the name of the first entry in volPath
// beyond the squirrel-owned reserved entries (the marker, its temporary
// file and the restore-history subtree), or "" when there is none. An entry is treated
// as content even if it's empty — a stale directory is enough to suggest
// the user did not intend to overwrite this tree blindly.
func firstLocalVolumeEntry(volPath string) (string, error) {
	entries, err := os.ReadDir(volPath)
	if err != nil {
		return "", fmt.Errorf("read volume directory: %w", err)
	}
	for _, e := range entries {
		switch e.Name() {
		case volmark.MarkerName, volmark.TempName, RestoreHistoryDirName:
			continue
		}
		return e.Name(), nil
	}
	return "", nil
}

// selfMarker builds the marker to stamp on first --init: the volume
// name plus the writing node and time, so an operator inspecting the
// marker later can answer "who claimed this root, and when?"
func selfMarker(ctx context.Context, s *store.Store, volumeName string) (volmark.Marker, error) {
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return volmark.Marker{}, fmt.Errorf("resolve self node: %w", err)
	}
	return volmark.Marker{
		Volume:    volumeName,
		Node:      self.Name,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func deriveStatus(r TransferResult) string {
	if r.FatalError {
		return store.RunStatusFailed
	}
	if r.Errors > 0 {
		return store.RunStatusPartial
	}
	return store.RunStatusSuccess
}

// PairsFor builds the list of (volume, target) pairs to sync given
// optional volume-name and destination/node-name filters. An empty
// volumeName means "every volume with sync_to declared"; an empty
// destinationName means "every target on the matched volume(s)". The
// destinationName matches against both destinations and nodes — they share
// a flat namespace from the user's perspective.
func PairsFor(cfg *config.Config, volumeName, destinationName string) ([]Pair, error) {
	if volumeName != "" {
		if _, ok := cfg.Volumes[volumeName]; !ok {
			return nil, fmt.Errorf("unknown volume %q", volumeName)
		}
	}
	if destinationName != "" {
		_, destinationOK := cfg.Destinations[destinationName]
		_, nodeOK := cfg.Nodes[destinationName]
		if !destinationOK && !nodeOK {
			return nil, fmt.Errorf("unknown destination or node %q", destinationName)
		}
	}
	var out []Pair
	for vname, vol := range cfg.Volumes {
		if volumeName != "" && vname != volumeName {
			continue
		}
		for _, dname := range vol.SyncTo {
			if destinationName != "" && dname != destinationName {
				continue
			}
			if dest, ok := cfg.Destinations[dname]; ok {
				out = append(out, Pair{Volume: vol, Destination: dest})
				continue
			}
			if node, ok := cfg.Nodes[dname]; ok {
				out = append(out, Pair{Volume: vol, Node: node})
				continue
			}
			return nil, fmt.Errorf("volume %s references destination or node %q not in config (config validation should have caught this)", vname, dname)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no (volume, destination) pairs match the request — check sync_to in your config")
	}
	return out, nil
}

// Pair is one matched (volume, target) pair returned by PairsFor.
// Exactly one of Destination / Node is non-nil; callers dispatch
// accordingly.
type Pair struct {
	Volume      *config.Volume
	Destination *config.Destination
	Node        *config.Node
}

// TargetName returns the name of whichever target slot is filled.
// Used by the CLI for per-pair output framing.
func (p Pair) TargetName() string {
	if p.Destination != nil {
		return p.Destination.Name
	}
	if p.Node != nil {
		return p.Node.Name
	}
	return ""
}

// IsNode reports whether this pair targets a peer node (vs. a destination).
func (p Pair) IsNode() bool { return p.Node != nil }

// RestoreOptions shape one Restore invocation. ToPath overrides the local
// target directory; when empty, the volume's declared path is used. The
// override is for "pull a recovery copy somewhere else": a restore into a
// directory other than the volume's replaces no file there.
type RestoreOptions struct {
	ToPath string
	DryRun bool
	// InPlace authorises restore against a non-empty live vol.Path.
	// Without it, restore refuses any default-target (ToPath unset)
	// run against a volume directory that contains anything beyond
	// the marker — too easy to wipe local edits accidentally. Every restore
	// into vol.Path preserves the prior bytes of an overwritten path under
	// .squirrel-restore-history/run-<id>/, as a mirror push preserves what
	// it overwrites.
	// Ignored when ToPath is set; the override is for "restore into
	// scratch" workflows where the operator already accepted the
	// target.
	InPlace bool
	// Paths, when set, brings back only these volume-relative files and
	// folders, by the rules of package pathselect.
	Paths []string
}

// Restore brings a volume back to the local filesystem, recording a
// kind='restore' runs row, reading the destination through squirrel's own
// transport. A mirror's every file is placed through a temporary file beside
// its path, checked against the index — or, on a fresh machine, against the
// mirror's receipts. The packed layout (which has no mirrored tree) resolves
// each present path to its content hash in the local index, fetches the
// object or pack member, and re-hashes it before writing. Restore is
// read-only against both the index and the destination — it never uploads,
// never mutates content rows. An in-place restore without InPlace is refused
// on a non-empty volume, and every file an in-place restore replaces moves
// into .squirrel-restore-history/run-<id>/.
func Restore(ctx context.Context, s *store.Store, vol *config.Volume, dest *config.Destination, opts RestoreOptions) (rep Report, err error) {
	rep = Report{Volume: vol.Name, Destination: dest.Name}
	if dest.Type == "kopia" {
		return rep, fmt.Errorf("destination %q is a kopia repository — restore from it with the kopia CLI (`kopia snapshot restore`)", dest.Name)
	}
	err = restoreInto(ctx, s, vol, opts, &rep, nil, func(run restoreRun) error {
		defer warnNothingRestored(ctx, s, run.volID, &rep)
		if dest.Layout == config.LayoutPacked {
			return restoreArchive(ctx, s, vol, dest, run, opts, &rep)
		}
		return restoreMirror(ctx, s, vol, dest, run, opts, &rep)
	})
	return rep, err
}

// restoreRun is what every restore settles before it fetches a file.
type restoreRun struct {
	volID int64
	// id is the runs row, zero on a dry run.
	id      int64
	inPlace bool
	// newHere is store.NewHere for the volume.
	newHere bool
	named   pathselect.Selection
}

// restoreInto takes the steps every restore shares, whatever it reads from, and
// calls pull to bring the files: it checks the target, keeps offload out of a
// folder it writes into, records the run and claims the folder. rep.Destination
// names what the restore reads from. reach, when set, asks the source for its
// list before the run is recorded and reports whether it arrived: the run of a
// restore which got none has an ordinary number.
func restoreInto(ctx context.Context, s *store.Store, vol *config.Volume, opts RestoreOptions, rep *Report, reach func() bool, pull func(restoreRun) error) error {
	targetInPlace, claim, err := checkRestoreTarget(vol, opts)
	if err != nil {
		return err
	}
	paths, err := pathselect.Clean(opts.Paths)
	if err != nil {
		return err
	}
	if slices.Contains(paths, ".") {
		paths = nil
	}
	if opts.DryRun && targetInPlace && len(paths) > 0 {
		claim, _ = needsClaim(vol)
	}
	if claim && len(paths) > 0 {
		return fmt.Errorf("volume %q at %s is missing or empty, and after a restore of named paths `squirrel index` would record every other file as missing: "+
			"restore the whole folder, or take the named files with --to <folder>", vol.Name, vol.Path)
	}
	// We deliberately don't require an existing index: a fresh machine
	// may have no DB rows yet, and a mirror restores from its own tree
	// then. We still create a volumes row so the runs row's FK resolves.
	v, err := getOrCreateVolumeForRestore(ctx, s, vol)
	if err != nil {
		return err
	}
	if targetInPlace && !opts.DryRun {
		lock, err := s.LockOffload(v.ID)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	run := restoreRun{volID: v.ID, inPlace: targetInPlace, named: pathselect.Select(paths)}
	if run.newHere, err = s.NewHere(ctx, v.ID); err != nil {
		return err
	}
	reached := reach == nil || reach()
	if run.id, err = beginRestoreRun(context.WithoutCancel(ctx), s, opts.DryRun, v.ID, rep.Destination, run.newHere && reached && len(paths) == 0); err != nil {
		return err
	}
	rep.InPlace = targetInPlace && !opts.DryRun && len(paths) == 0
	if claim && reached {
		if err := claimFolder(ctx, s, vol); err != nil {
			return fmt.Errorf("volume %q: %w", vol.Name, err)
		}
		defer unclaimIfNothingLanded(vol, rep)
	}
	return pull(run)
}

// rowsToRestore lists the index rows that a restore from a destination goes by:
// those which named takes, and that of each named file recorded as missing. It
// returns none, and no error, where the index has no row to go by, which leaves
// a mirror to be walked.
func rowsToRestore(ctx context.Context, s *store.Store, volumeID int64, named pathselect.Selection) ([]store.PathDelta, error) {
	rows, err := s.ListRestorableContent(ctx, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list restorable content: %w", err)
	}
	indexed := len(rows) > 0
	rows = slices.DeleteFunc(rows, func(r store.PathDelta) bool { return !named.Takes(r.Path) })
	for _, sel := range named.Missed() {
		file, err := s.GetByPath(ctx, volumeID, sel)
		if err != nil && !store.IsNotFound(err) {
			return nil, err
		}
		if file.Status == store.StatusMissing && slices.Contains(named.Missed(), sel) {
			named.Takes(sel)
			rows = append(rows, store.PathDelta{Path: sel, ContentID: file.ContentID, Blake3: file.Blake3, SizeBytes: file.SizeBytes, MtimeNs: file.MtimeNs})
		}
	}
	if !indexed && len(rows) == 0 {
		return nil, nil
	}
	return rows, namedNothing(named)
}

// namedNothing fails a restore where one of its paths matched no file.
func namedNothing(named pathselect.Selection) error {
	if missed := named.Missed(); len(missed) > 0 {
		return fmt.Errorf("no file to restore at %s, so nothing was written; if it is a folder whose files were deleted, name each file to bring it back", firstNames(missed))
	}
	return nil
}

// warnNothingRestored says why a successful restore brought no file back, when
// the index records files of the volume as deleted.
func warnNothingRestored(ctx context.Context, s *store.Store, volumeID int64, rep *Report) {
	if rep.Status != store.RunStatusSuccess || rep.Transfer.Transferred+rep.Transfer.Checked > 0 {
		return
	}
	deleted, err := s.CountMissingFilesInVolume(ctx, volumeID)
	if err != nil || deleted == 0 {
		return
	}
	rep.Warnings = append(rep.Warnings, fmt.Sprintf("nothing to restore: the index records %d file(s) of volume %q as deleted, and a restore leaves those out unless you name the file. "+
		"An index snapshot taken before they were deleted brings them back: `squirrel restore --whole-computer --from %s` lists the snapshots, and `--snapshot <name> --execute` installs one and restores",
		deleted, rep.Volume, rep.Destination))
}

// checkRestoreTarget applies the in-place gates and reports whether the
// restore writes into the live volume path, and whether it claims that folder
// first. "In-place" is the dangerous direction: an unset ToPath is the
// canonical request, but a caller who explicitly passes ToPath == vol.Path is
// asking for the same thing and goes through the same gates.
//
// Into the live path, a folder that is missing or empty is claimed. One that
// holds files needs a marker naming this volume, and is refused when
// non-empty unless InPlace — the most realistic data-loss path, where the
// destination's view replaces local edits. A genuine scratch --to bypasses
// the gates, because the operator redirected to an unrelated directory.
func checkRestoreTarget(vol *config.Volume, opts RestoreOptions) (inPlace, claim bool, err error) {
	inPlace, err = isInPlaceRestore(vol, opts.ToPath)
	if err != nil || opts.DryRun || !inPlace {
		return inPlace, false, err
	}
	claim, err = needsClaim(vol)
	if err != nil || claim || opts.InPlace {
		return true, claim, err
	}
	entry, err := firstLocalVolumeEntry(vol.Path)
	if err != nil {
		return true, false, err
	}
	if entry != "" {
		return true, false, fmt.Errorf("volume %q at %s is not empty — pass --in-place to overwrite (a per-run history of replaced files lands under %s/run-<id>/) or --to <scratch-path> to restore into a different directory", vol.Name, vol.Path, RestoreHistoryDirName)
	}
	return true, false, nil
}

// unclaimIfNothingLanded takes the marker back from a folder the restore
// claimed and then put no file into, so that `squirrel index` still refuses it.
func unclaimIfNothingLanded(vol *config.Volume, rep *Report) {
	if rep.Transfer.Transferred == 0 {
		_ = os.Remove(volmark.Path(vol.Path))
	}
}

// isInPlaceRestore reports whether the restore target equals
// vol.Path. The CLI's --to flag is for "restore into a scratch
// directory" — when the operator points it at the live volume itself
// (or leaves it unset), the safety gates that apply to the default
// path must still fire.
func isInPlaceRestore(vol *config.Volume, toPath string) (bool, error) {
	if toPath == "" {
		return true, nil
	}
	absTo, err := filepath.Abs(toPath)
	if err != nil {
		return false, fmt.Errorf("resolve --to path %s: %w", toPath, err)
	}
	absVol, err := filepath.Abs(vol.Path)
	if err != nil {
		return false, fmt.Errorf("resolve vol.Path %s: %w", vol.Path, err)
	}
	if filepath.Clean(absTo) == filepath.Clean(absVol) {
		return true, nil
	}
	toInfo, toErr := os.Stat(absTo)
	volInfo, volErr := os.Stat(absVol)
	return toErr == nil && volErr == nil && os.SameFile(toInfo, volInfo), nil
}

func getOrCreateVolumeForRestore(ctx context.Context, s *store.Store, vol *config.Volume) (store.Volume, error) {
	if v, err := s.GetVolumeByName(ctx, vol.Name); err == nil {
		// Mirror index.resolveNamedVolume's mismatch guard: a stale
		// volumes.path would otherwise cause the next `squirrel index`
		// to refuse with the same conflict, leaving the user wondering
		// when the drift was introduced. Surface it here at the moment
		// of writing into the run row.
		if v.Path != vol.Path {
			return store.Volume{}, volmark.MovedError(vol.Name, v.Path, vol.Path)
		}
		return v, nil
	} else if !store.IsNotFound(err) {
		return store.Volume{}, fmt.Errorf("lookup volume: %w", err)
	}
	v, err := s.CreateVolume(ctx, vol.Name, vol.Path)
	if err != nil {
		return store.Volume{}, fmt.Errorf("create volume %q: %w", vol.Name, err)
	}
	return v, nil
}
