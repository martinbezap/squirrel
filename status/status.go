// Package status is squirrel's shared "am I safe?" query layer. It reads
// the local index and config and produces, per configured volume and per
// (volume × target), the coverage and durability facts both the CLI
// `squirrel status` command and the TUI dashboard render — friction-log
// F16 (per-target sync coverage), F17 and F23 (durability and offload
// readiness). It also says whether the key file and its recovery kit need
// attention. It is read-only introspection (ux-principle 2): it opens no
// run, reads no disk bytes but the key file, and mutates nothing.
//
// The package returns data and a severity per cell; it does not format for
// any particular surface beyond the neutral HumanBytes helper. Each
// consumer renders the Report its own way while sharing one source of
// truth for the facts and their severities.
package status

import (
	"fmt"
	"time"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/store"
)

// Level is the "am I safe?" severity of a cell, a volume, or the whole
// report. It is ordered so the worst of a set is its maximum, and it maps
// directly onto the CLI's scriptable exit code via ExitCode.
type Level int

const (
	// LevelNeutral is an informational state that says nothing about
	// safety: the sync coverage of a target this node never pushes to, a durability
	// figure for a volume with no offload policy, content that does not
	// originate locally. It never escalates the worst-of aggregation and
	// contributes exit code 0.
	LevelNeutral Level = iota
	// LevelOK is an affirmatively-healthy state — caught up within cadence,
	// durable and freshly verified. "You may close the laptop."
	LevelOK
	// LevelWarn is amber: not caught up yet, needs a one-time bootstrap,
	// a file offload would refuse on a required target, evidence aged past
	// the policy. Recoverable and expected, not a failure.
	LevelWarn
	// LevelCritical is red: a latched alarm, a refused sync that regressed
	// from a prior success, a failed transfer, or a pair far past its
	// cadence. Something is wrong and needs attention.
	LevelCritical
)

// String renders a Level as a short lowercase word for CLI output and
// tests. It is deliberately stable — scripts and golden tests key on it.
func (l Level) String() string {
	switch l {
	case LevelNeutral:
		return "neutral"
	case LevelOK:
		return "ok"
	case LevelWarn:
		return "amber"
	case LevelCritical:
		return "red"
	default:
		return "unknown"
	}
}

// ExitCode maps a Level onto the process exit status `squirrel status`
// returns: 0 for green/neutral, 1 for amber, 2 for red. Neutral and OK
// share 0 because neither reports a problem to a script.
func (l Level) ExitCode() int {
	switch l {
	case LevelWarn:
		return 1
	case LevelCritical:
		return 2
	default:
		return 0
	}
}

// worst returns the higher-severity of two levels.
func worst(a, b Level) Level {
	if b > a {
		return b
	}
	return a
}

// Standing is a per-target standing state carried over from #157: an
// abnormal condition that persists across cadence ticks until resolved,
// rather than a single run's outcome.
type Standing int

const (
	// StandingNone means no standing condition — the target's health is
	// whatever its latest sync freshness says.
	StandingNone Standing = iota
	// StandingNeedsBootstrap is a fresh destination awaiting its one-time
	// `sync --init`: the latest run refused with a bootstrap reason and the
	// pair has never had a successful sync. Amber — an expected human step,
	// not a fault (F10).
	StandingNeedsBootstrap
	// StandingRefused is a preflight safety gate declining after the pair
	// had previously succeeded (a marker gone missing, a layout guard) —
	// the destination broke. Red (F26).
	StandingRefused
	// StandingAlarm is a latched verify mismatch on the destination (F30).
	// Red until an operator clears it.
	StandingAlarm
)

// String renders a Standing as a short word for display and tests.
func (s Standing) String() string {
	switch s {
	case StandingNeedsBootstrap:
		return "needs-init"
	case StandingRefused:
		return "refused"
	case StandingAlarm:
		return "alarm"
	default:
		return "ok"
	}
}

// TargetKind classifies a target name against this node's config: a local
// destination, a peer node, or a relayed target named only in
// offload_requires (evidence for it arrives via a peer durability pull;
// this node has no local config for it).
type TargetKind string

const (
	KindDestination TargetKind = "destination"
	KindNode        TargetKind = "node"
	KindRelayed     TargetKind = "relayed"
)

// HumanBytes renders a byte count in binary units with one decimal place
// above KiB, for the "N GB offloadable now" figure both surfaces show. It
// is the one formatting helper the library exposes, because the two
// consumers must render identical numbers.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// Report is the whole snapshot for one node: every configured volume with
// its per-target coverage and durability. Now is the instant every age and
// staleness judgement in the report was taken against, so a consumer
// renders one coherent moment.
type Report struct {
	Now     time.Time
	Volumes []VolumeStatus
	// ConfigDrift is the standing config-drift latch (F9) when the agent
	// has noticed its config file change on disk since it loaded it, or nil
	// when the running config still matches the file. Unlike everything
	// else in the report it is node-wide: the agent's whole picture of
	// volumes, destinations, and cadences comes from that one file.
	ConfigDrift *ConfigDrift
	// Keys is the state of the key file and its recovery kit, node-wide like
	// ConfigDrift.
	Keys Keys
	// UntargetedAlarms are the standing alarms of destinations that no volume
	// names as a target, so no row shows them. Node-wide like ConfigDrift.
	UntargetedAlarms []store.DestinationAlarm
}

// Level is the worst level across every volume, floored by NodeLevel — the
// report's single "am I safe?" answer and the basis for the CLI exit code.
func (r Report) Level() Level {
	l := r.NodeLevel()
	for _, v := range r.Volumes {
		l = worst(l, v.Level())
	}
	return l
}

// NodeLevel is the severity of what concerns the whole node: red while an
// untargeted alarm stands, else amber while config drift or a key file warning
// does.
func (r Report) NodeLevel() Level {
	switch {
	case len(r.UntargetedAlarms) > 0:
		return LevelCritical
	case r.ConfigDrift != nil || len(r.Keys.Warnings) > 0:
		return LevelWarn
	}
	return LevelNeutral
}

// ConfigDrift is the node-wide "the config file changed under the running
// agent" standing state (F9): part of the operator's edit is not in force,
// and will not be until they act.
//
// Amber, not red: nothing is broken or lost, an intended change simply has
// not taken effect — the same severity class as needs-init, an expected
// human step standing between the machine and green. What makes it worth
// latching is that the failure it prevents is silent, not loud: rotated
// credentials that only exist in the file, or a volume added to config that
// nothing is backing up yet.
//
// The agent adopts what it can of an edit on its own (#204), so a standing
// latch always carries *why* it is still standing: PendingKeys when only
// process-shaped keys are left, ApplyError when nothing could be applied at
// all. Both empty means the agent could not reload — an embedder, or a
// config file it was not started from — and the whole edit awaits a restart.
type ConfigDrift struct {
	// Path is the config file the running agent loaded.
	Path string
	// PendingKeys are the config keys whose change needs an agent restart,
	// after the agent applied everything it could in place.
	PendingKeys []string
	// ApplyError is why the edit could not be adopted at all: the file no
	// longer loads, or state derived from it could not be rebuilt.
	ApplyError string
	// Since is how long the drift has stood — the age of the detection, not
	// of the edit, which squirrel cannot know.
	Since time.Duration
}

// VolumeStatus is one configured volume's coverage and durability.
type VolumeStatus struct {
	Name string
	Path string
	// Indexed is true when the volume has a row in the local index (it has
	// been indexed at least once). A configured-but-never-indexed volume is
	// Indexed=false with no targets carrying run history — the F4 "a freshly
	// configured machine reports nothing" gap, surfaced as amber rather than
	// a blank screen.
	Indexed bool
	// volumeID is the volume's row in the index, zero until it is indexed.
	volumeID int64
	// FolderMissing is true when nothing is at Path.
	FolderMissing bool
	// MarkerMissing is true when an indexed volume's folder has no marker.
	MarkerMissing bool
	// MarkerVolume is the volume the folder's marker names, when that is
	// another one.
	MarkerVolume string
	// IndexedPath is the path the index has for the volume, when the config
	// names another one.
	IndexedPath string
	// LastIndexAgo is the age of the most recent successful index run, or
	// nil when the volume has never been indexed.
	LastIndexAgo *time.Duration
	Targets      []TargetStatus
	// Fleet is every other place the volume lives — peer nodes and
	// destinations alike — with how current each copy is relative to this
	// one (#187). Where Targets answers "is this target caught up with my
	// pushes", Fleet answers "where else does this volume live, and how
	// far behind is each copy", including places this node never pushes to.
	Fleet []FleetPlace
	// VerifyFailures are what stands against the destinations among Targets
	// and Fleet until `verify` succeeds over them.
	VerifyFailures []VerifyFailure
	// Offload is the volume's offload-readiness tally ("N GB offloadable
	// now"). Offload.Applicable is false for a volume with no offload
	// policy.
	Offload OffloadReadiness
	// Unheld counts the freed files that no configured destination or machine is
	// proven to hold, and UnheldFirst is the first of them in path order.
	Unheld      int
	UnheldFirst string
	// Accepted counts the such files that have a tombstone, which Unheld leaves
	// out.
	Accepted int
	// Waiting are the deletions that wait for a person, by the machine they are
	// for.
	Waiting map[string]WaitingDeletions
	// OldVersions counts the replaced and deleted files that wait in the folder's
	// history for a sync to remove them.
	OldVersions OldVersions
	// Changed are the files of an archive which were edited or went missing here
	// since a machine agreed on them.
	Changed deletions.Changes
	// pending is set without a current count of the volume's files.
	pending    bool
	holdsFreed map[string]bool
}

// Level is the worst level across the volume's targets and fleet places,
// escalated to amber when the volume has never been indexed, its folder is not
// the one that was indexed, a verify failure stands or a freed file has no
// proven copy and no tombstone, or deletions wait for a person. A volume without a
// current count of its files is never green.
func (v VolumeStatus) Level() Level {
	l := LevelNeutral
	if !v.Indexed || v.folderLost() || len(v.VerifyFailures) > 0 || v.Unheld > 0 || len(v.Waiting) > 0 {
		l = LevelWarn
	}
	for _, t := range v.Targets {
		l = worst(l, t.Level())
	}
	for _, p := range v.Fleet {
		l = worst(l, p.Level)
	}
	if v.pending && l == LevelOK {
		return LevelNeutral
	}
	return l
}

// folderLost reports a configured folder that is missing, unmarked, marked as
// another volume or declared at another path than the indexed one.
func (v VolumeStatus) folderLost() bool {
	return v.FolderMissing || v.MarkerMissing || v.MarkerVolume != "" || v.IndexedPath != ""
}

// TargetStatus is one (volume × target) cell: is this target caught up,
// and are the volume's files durable on it?
type TargetStatus struct {
	Name string
	Kind TargetKind
	// SyncTarget is true when the target is in the volume's sync_to (this
	// node pushes to it). Required is true when it is in offload_requires
	// (its durability gates offload). A relayed target is Required but not
	// a SyncTarget.
	SyncTarget bool
	Required   bool
	// Cadence is the volume's sync_every; lateness of the last sync is
	// judged relative to it, not a global constant. Zero means no scheduled
	// cadence, so a successful sync of any age reads as OK.
	Cadence time.Duration
	// LastSyncAgo is the age of the most recent successful sync to this
	// target, or nil when this node has never successfully synced it (or
	// never pushes to it — a relayed target). For a SyncTarget, a sync from
	// before the destination's last reset counts as none.
	LastSyncAgo *time.Duration
	// Standing is the target's standing state (alarm / refused /
	// needs-bootstrap / none).
	Standing Standing
	// StandingDetail explains the standing state in the surface's own
	// words: the latched alarm's detail under StandingAlarm. Empty for the
	// standings that are fully described by their name.
	StandingDetail string
	// LastOutcome is the status of the pair's most recent terminal sync run
	// (success / partial / failed / refused / aborted), or "" when this
	// node has never run a sync against the target. It lets a surface name
	// a failed transfer precisely, distinct from an aged-out success.
	LastOutcome string
	// Interrupted is set when a push to this target, later than the last one to
	// end, was cut off. OpenRun is the id of its run while that still reads
	// running, which keeps the next push from starting.
	Interrupted bool
	OpenRun     int64
	// SyncLevel is the severity of the coverage dimension alone (freshness,
	// standing state, VerifyFailed and Unverified); durability is scored
	// separately in Durability.
	SyncLevel Level
	// VerifyFailed or Unverified is set when the volume's VerifyFailures name
	// this target: Unverified for an IndexRestored or an Overdue one, VerifyFailed
	// otherwise.
	VerifyFailed, Unverified bool
	// Durability is how safe the volume's files are on this target, or nil
	// when durability is not tracked for the pair (a non-required target with
	// no recorded vector).
	Durability *Durability
}

// Level is the worst of the target's coverage and durability dimensions.
func (t TargetStatus) Level() Level {
	l := t.SyncLevel
	if t.Durability != nil {
		l = worst(l, t.Durability.Level)
	}
	return l
}

// FleetState is a fleet row's headline: how the content at that place
// compares with the content this machine holds.
type FleetState int

const (
	// FleetUnknown means this node holds no coverage evidence about the
	// place — it has never put anything there, or the evidence predates
	// durability vectors. It is deliberately the zero value: a row that
	// nothing has answered must not read as agreement.
	FleetUnknown FleetState = iota
	// FleetSame means every present file here is covered by that place's
	// recorded coverage, and nothing suggests it holds more.
	FleetSame
	// FleetBehind means content here has not reached that place. Missing
	// counts how much.
	FleetBehind
	// FleetAhead means that place asserts coverage of content this node has
	// never seen — the hub's view of a laptop whose photos it has not
	// received yet. It is an inference from a watermark, not an inventory
	// (see FleetPlace.Ahead), so it never escalates severity on its own.
	FleetAhead
	// FleetDiverged is both at once: each side holds content the other
	// does not.
	FleetDiverged
)

// String renders a FleetState as the short lowercase word both surfaces
// print. Stable — golden tests key on it.
func (f FleetState) String() string {
	switch f {
	case FleetSame:
		return "same"
	case FleetBehind:
		return "behind"
	case FleetAhead:
		return "ahead"
	case FleetDiverged:
		return "diverged"
	default:
		return "unknown"
	}
}

// FleetPlace is one other place a volume lives — a peer node or a
// destination — described from this machine's index. It is a peer of
// TargetStatus rather than a field on it: TargetStatus answers "is my push
// to this target caught up and is my content durable there", while a fleet
// row answers the different question "how much of what I hold has reached
// that place, when did it last change, and how old is everything I just
// said". Places this node never pushes to (an edge machine that pushes to
// this hub, a destination only a peer can reach) have a fleet row and no
// target row.
//
// Every figure here is computed from the local index — the durability
// vector's per-origin watermarks against this volume's own origin
// coordinates — so a fleet row needs no new exchange with the place it
// describes. What it costs instead is currency: the row is only as fresh as
// AsOfAgo, which is why that column is not optional (ux-principle 3).
type FleetPlace struct {
	Name string
	Kind TargetKind
	// SyncTarget and Required carry the same meaning as on TargetStatus:
	// this node pushes to the place, and/or its durability gates offload.
	// A place with neither is one this node exchanges with but puts
	// nothing on — informational, never a reason to leave green.
	SyncTarget bool
	Required   bool
	// State is the row's headline. It is what the place's recorded
	// coverage says, without regard to how old that recording is; Stale
	// carries that separately, and FleetStateLabel folds the two together
	// so no surface can print a stale claim as a current one.
	State FleetState
	// Missing is the number of files the place lacks: present ones that its
	// recorded coverage doesn't reach or the last push to it can't have carried,
	// and freed ones it has no record of. MissingKnown is false when this node
	// holds no coverage evidence for the place and knows of no freed file it
	// lacks. Missing is zero then because nothing is known.
	Missing      int
	MissingKnown bool
	// Ahead reports that the place asserts durability for content beyond
	// this node's highest known origin run — it holds something never seen
	// here. It is a watermark comparison, not an inventory: it cannot say
	// how many files, and a place that holds nothing new can still read
	// ahead if it once relayed a coordinate this node later lost track of.
	// Hence it is reported, never scored.
	Ahead bool
	// LastChangeAgo is how long ago content at that place last changed as
	// far as this node knows — the freshest of its own successful sync to
	// the place and, for a peer, the last exchange the peer initiated. Nil
	// when no exchange has ever landed.
	LastChangeAgo *time.Duration
	// LastVerifiedAgo is, on a destination `verify` runs on, the age of the
	// last successful check. Nil on a machine and a relayed
	// destination, and where there is no such check.
	LastVerifiedAgo *time.Duration
	// NeverVerified is set on a destination `verify` runs on that has no
	// successful check on record.
	NeverVerified bool
	// AsOfAgo is how long ago this node last learned anything about the
	// place: its last successful push, its last exchange, or the last
	// durability component that landed for it. Nil when this node has
	// never heard from it. Every other field in the row is a fact as of
	// this moment and no later.
	AsOfAgo *time.Duration
	// Stale is true when AsOfAgo has run past the budget this relationship
	// declares — the volume's sync cadence for a place this node pushes
	// to, its offload_max_evidence_age for a place whose evidence only
	// arrives relayed. A stale row keeps its last known figures and stops
	// claiming they are current.
	Stale bool
	Level Level
}

// Durable is what the DURABLE column reads for a target.
type Durable string

const (
	DurableYes Durable = "yes"
	DurableNo  Durable = "no"
	// DurableNotApplicable is a volume with no file to answer for.
	DurableNotApplicable Durable = "n/a"
	// DurableUnknown is an offload-required target without a current count.
	DurableUnknown Durable = "unknown"
)

// Durability is how safe the files of a volume are on one target.
type Durability struct {
	// LocalContent is true when this node originates present content in the
	// volume.
	LocalContent bool
	// Durable answers, on an offload-required target, whether offload would
	// free every present file of the volume as far as that target and this
	// node's records go, files from other machines included. On any other
	// target it answers whether the target lacks no present file and the
	// durability vector covers this node's highest local origin run.
	Durable Durable
	// Method is the verify method behind the covering component, one of the
	// store.VerifyMethod values, or "" when there is no component.
	Method string
	// EvidenceAge is how long ago the covering component was last verified,
	// or nil when unknown (no component, or a component that never carried
	// a verification instant).
	EvidenceAge *time.Duration
	// MaxEvidenceAge is the volume's offload_max_evidence_age; zero means no
	// staleness policy. Stale is true when the policy is set and the
	// evidence is older than it (or its age is unknown).
	MaxEvidenceAge time.Duration
	Stale          bool
	Level          Level
}

// OffloadReadiness is a volume's "what could I offload right now" tally.
type OffloadReadiness struct {
	// Applicable is false when the volume declares no offload policy.
	Applicable       bool
	OffloadableFiles int
	OffloadableBytes int64
	PresentFiles     int
	PresentBytes     int64
	// RefusedFiles counts, per offload-required target, the present files
	// offload refuses there.
	RefusedFiles map[string]int
	// Pending is true without a current count of the volume.
	Pending bool
}

func (o OffloadReadiness) durableOn(target string) Durable {
	switch {
	case o.Pending:
		return DurableUnknown
	case o.PresentFiles == 0:
		return DurableNotApplicable
	case o.RefusedFiles[target] > 0:
		return DurableNo
	}
	return DurableYes
}
