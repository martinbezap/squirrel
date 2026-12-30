package status

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mbertschler/squirrel/store"
)

// This file holds the neutral text labels every surface renders from a
// Report. They live in the query layer so the CLI grid and the TUI
// dashboard show identical words for identical facts (the "build the
// shared layer once, consume it from both" contract); each surface adds
// only its own colour and framing. The functions return strings and never
// write to any stream, keeping the library free of I/O.

// HumanAge renders a duration in the largest useful whole unit (5s, 3m,
// 2h, 4d), the compact form both the CLI grid and the TUI use for ages. An age
// of a time that a clock ahead dated in the future is 0s.
func HumanAge(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// IndexLabel renders a volume's index freshness, what is wrong with its
// folder, or the never-indexed gap
// (friction-log F4 — a configured-but-unindexed volume must say so, not
// render blank).
func IndexLabel(v VolumeStatus) string {
	if v.IndexedPath != "" {
		return fmt.Sprintf("folder is at %q in the index but config says %q: index, sync and offload refuse it until `path` is %q again",
			v.IndexedPath, v.Path, v.IndexedPath)
	}
	if v.FolderMissing {
		return "folder missing"
	}
	if v.MarkerMissing {
		return "folder has no marker"
	}
	if v.MarkerVolume != "" {
		return fmt.Sprintf("folder is marked as volume %q", v.MarkerVolume)
	}
	if !v.Indexed || v.LastIndexAgo == nil {
		return "never indexed"
	}
	return HumanAge(*v.LastIndexAgo) + " ago"
}

// RoleLabel names why a target is in the grid: a sync destination, an
// offload-gating target, or both.
func RoleLabel(t TargetStatus) string {
	switch {
	case t.SyncTarget && t.Required:
		return "sync+offload"
	case t.SyncTarget:
		return "sync"
	case t.Required:
		return "offload"
	default:
		return "—"
	}
}

// LastSyncLabel renders the last successful sync's age, "never" for a
// configured-but-unsynced target, or "relayed" for a target this node
// never pushes to (its evidence arrives via a peer durability pull).
func LastSyncLabel(t TargetStatus) string {
	if !t.SyncTarget {
		return "relayed"
	}
	if t.LastSyncAgo == nil {
		return "never"
	}
	return HumanAge(*t.LastSyncAgo) + " ago"
}

// StateLabel names the coverage state, most-specific first: an alarm, a refusal
// and a failed run, then an interrupted push, which is later than the runs
// behind the words after it: the other standing state, a partial run, a failed
// or missing verify and then freshness.
func StateLabel(t TargetStatus) string {
	switch {
	case t.Standing == StandingAlarm:
		return "alarm"
	case t.Standing == StandingRefused:
		return "refused"
	case t.LastOutcome == "failed":
		return "failed"
	case t.Interrupted:
		return "interrupted"
	case t.Standing == StandingNeedsBootstrap:
		return "needs-init"
	case t.LastOutcome == "partial":
		return "partial"
	}
	if t.VerifyFailed && t.SyncLevel < LevelCritical {
		return "verify-failed"
	}
	if t.Unverified && t.SyncLevel < LevelCritical {
		return "unverified"
	}
	if !t.SyncTarget {
		return "—"
	}
	if t.LastSyncAgo == nil {
		return "never-synced"
	}
	switch t.SyncLevel {
	case LevelWarn:
		return "late"
	case LevelCritical:
		return "stalled"
	default:
		return "ok"
	}
}

// InterruptedLabel is the line under the grid for a target whose push of volume
// was cut off, and "" for any other.
func InterruptedLabel(volume string, t TargetStatus) string {
	if !t.Interrupted {
		return ""
	}
	next := fmt.Sprintf("run `squirrel sync %s --to %s`", volume, t.Name)
	if t.OpenRun != 0 {
		next = fmt.Sprintf("run `squirrel runs fail %d`, then `squirrel sync %s --to %s`", t.OpenRun, volume, t.Name)
	}
	return fmt.Sprintf("%s: a sync was interrupted before it finished: %s", t.Name, next)
}

// VerifyFailureLabel is the line under the grid for a VerifyFailure: which
// destination, since when, why, and the way out. The reason can quote a file
// name, so whatever a terminal would act on is blanked.
func VerifyFailureLabel(f VerifyFailure) string {
	if f.Overdue {
		return overdueLabel(f)
	}
	if f.IndexRestored {
		return fmt.Sprintf("%s: not checked since the index was restored from a snapshot %s ago: run `squirrel verify %s`",
			f.Destination, HumanAge(f.Ago), f.Destination)
	}
	next := fmt.Sprintf("run `squirrel verify %s`", f.Destination)
	switch {
	case f.FoundLoss && f.Machine:
		next += `, which names what is lost, and see "A machine lost an offloaded file" in the verification guide`
	case f.FoundLoss && f.Mirror:
		next = `see "A mirror copy is gone or changed" in the verification guide`
	case f.FoundLoss:
		next += `, which names what is lost, and see "Repairing a lost object or pack" in the verification guide`
	case f.Unfinished && !f.Machine:
		next = fmt.Sprintf("make sure that it is connected and readable, and %s. If it is broken for good, `squirrel destination reset %s --dry-run` lists what would be given up.", next, f.Destination)
	}
	return fmt.Sprintf("%s: verify failed %s ago: %s; %s",
		f.Destination, HumanAge(f.Ago), strings.Map(printableOrSpace, f.Reason), next)
}

func overdueLabel(f VerifyFailure) string {
	last := " and has had no successful check yet"
	if !f.NeverChecked {
		last = fmt.Sprintf(", last successful check %s ago", HumanAge(f.Ago))
	}
	return fmt.Sprintf("%s: holds offloaded files%s: run `squirrel verify %s`", f.Destination, last, f.Destination)
}

// UntargetedAlarmLabel is the node-wide line for one of the report's
// UntargetedAlarms.
func UntargetedAlarmLabel(a store.DestinationAlarm, now time.Time) string {
	if a.Kind == store.AlarmKindFilesLost {
		return fmt.Sprintf("%s: files lost, first noticed %s ago: %s; a file of the folder comes back with the next sync of a machine that has it, "+
			"an old version in .squirrel-history does not. "+
			"Once you have seen this: `squirrel verify clear-alarm %[1]s`", a.Destination, HumanAge(now.Sub(time.Unix(0, a.RaisedAtNs))), a.Detail)
	}
	return fmt.Sprintf("%s: alarm raised %s ago: %s; run `squirrel verify %s`",
		a.Destination, HumanAge(now.Sub(time.Unix(0, a.RaisedAtNs))), a.Detail, a.Destination)
}

func printableOrSpace(r rune) rune {
	if unicode.IsPrint(r) {
		return r
	}
	return ' '
}

// DurableLabel renders what the target's Durability answers, and — when
// nothing is tracked at all.
func DurableLabel(t TargetStatus) string {
	if t.Durability == nil {
		return "—"
	}
	return string(t.Durability.Durable)
}

// MethodLabel renders the verify method behind the covering component.
func MethodLabel(t TargetStatus) string {
	if t.Durability == nil || t.Durability.Method == "" {
		return "—"
	}
	return t.Durability.Method
}

// EvidenceLabel renders the evidence age, and — when the volume sets
// offload_max_evidence_age — the age against that budget, flagging stale
// evidence loudly.
func EvidenceLabel(t TargetStatus) string {
	d := t.Durability
	if d == nil || !d.LocalContent {
		return "—"
	}
	age := "unknown"
	if d.EvidenceAge != nil {
		age = HumanAge(*d.EvidenceAge)
	}
	if d.MaxEvidenceAge > 0 {
		age = fmt.Sprintf("%s / %s", age, HumanAge(d.MaxEvidenceAge))
	}
	if d.Stale {
		age += " STALE"
	}
	return age
}

// FleetStateLabel renders a fleet row's headline, folding staleness into
// it: a row whose facts have run past the relationship's own budget reads
// "unknown" whatever those facts say, so a place gone dark can never
// present month-old agreement as current agreement (ux-principle 3). The
// figures themselves stay on the row — they are the last thing known, and
// saying so is different from claiming it still holds.
func FleetStateLabel(p FleetPlace) string {
	if p.Stale {
		return "unknown"
	}
	return p.State.String()
}

// FleetMissingLabel renders how many present files have not reached the
// place, or — when this node holds no coverage evidence for it at all, a
// state that must not render as zero.
func FleetMissingLabel(p FleetPlace) string {
	if !p.MissingKnown {
		return "—"
	}
	return strconv.Itoa(p.Missing)
}

// FleetChangeLabel renders when content at the place last changed as far as
// this node knows. With no exchange on record it reads "never" for a place
// this node pushes to — nothing has ever gone there — and "unknown" for one
// whose contents only ever change at someone else's hand.
func FleetChangeLabel(p FleetPlace) string {
	absent := "unknown"
	if p.SyncTarget {
		absent = "never"
	}
	return agoLabel(p.LastChangeAgo, absent)
}

// FleetVerifiedLabel renders when the copies at the place were last checked:
// "never" for a destination `verify` can check and has not, "unknown" where
// this node can't tell.
func FleetVerifiedLabel(p FleetPlace) string {
	absent := "unknown"
	if p.NeverVerified {
		absent = "never"
	}
	return agoLabel(p.LastVerifiedAgo, absent)
}

// FleetAsOfLabel renders how long ago this node last learned anything about
// the place. It is the row's own freshness: every other cell is a fact as
// of this moment and no later.
func FleetAsOfLabel(p FleetPlace) string {
	return agoLabel(p.AsOfAgo, "never")
}

// agoLabel renders an age as "4m ago", or the supplied word when the
// instant is unknown.
func agoLabel(d *time.Duration, absent string) string {
	if d == nil {
		return absent
	}
	return HumanAge(*d) + " ago"
}

// UnheldLabel is the line for the volume's offloaded files that nothing is proven
// to hold, and "" for a volume with none.
func UnheldLabel(v VolumeStatus) string {
	if v.Unheld == 0 {
		return ""
	}
	subject, first, them := fmt.Sprintf("%d offloaded files have", v.Unheld), "first ", "them"
	if v.Unheld == 1 {
		subject, first, them = "1 offloaded file has", "", "it"
	}
	return fmt.Sprintf("%s no proven copy (%s%s): `squirrel tombstone %s` lists %s and says what to do. It changes nothing.",
		subject, first, strings.Map(printableOrSpace, v.UnheldFirst), v.Name, them)
}

// AcceptedLabel is the line for the volume's offloaded files with a tombstone,
// and "" for a volume with none.
func AcceptedLabel(v VolumeStatus) string {
	subject, them := fmt.Sprintf("%d offloaded files are", v.Accepted), "them"
	switch v.Accepted {
	case 0:
		return ""
	case 1:
		subject, them = "1 offloaded file is", "it"
	}
	return fmt.Sprintf("%s gone forever, which you accepted: `squirrel tombstone %s` lists %s", subject, v.Name, them)
}

// ChangedLabel is the line for the files of an archive which were edited or went
// missing here, and "" for a volume with none or whose mode is not heard yet.
func ChangedLabel(v VolumeStatus) string {
	edited, missing := len(v.Changed.Edited), len(v.Changed.Missing)
	if !v.Changed.Heard || edited+missing == 0 {
		return ""
	}
	var what, brings string
	switch {
	case missing == 0 && edited == 1:
		what, brings = "1 edited file", "the original back and keeps your version beside it"
	case missing == 0:
		what, brings = fmt.Sprintf("%d edited files", edited), "the originals back and keeps your versions beside them"
	case edited == 0 && missing == 1:
		what, brings = "1 missing file", "it back"
	case edited == 0:
		what, brings = fmt.Sprintf("%d missing files", missing), "them back"
	case edited == 1:
		what, brings = fmt.Sprintf("1 edited file and %d missing", missing), "the originals back and keeps your version of the edited one beside it"
	default:
		what, brings = fmt.Sprintf("%d edited files and %d missing", edited, missing), "the originals back and keeps your versions beside them"
	}
	suchAs, them := ", such as ", "them"
	if edited+missing == 1 {
		suchAs, them = ", ", "it"
	}
	first := slices.Concat(v.Changed.Edited, v.Changed.Missing)[0]
	return fmt.Sprintf("%s in this archive%s%s: the next sync brings %s. `squirrel index %s` names %s.",
		what, suchAs, strings.Map(printableOrSpace, first), brings, v.Name, them)
}

// OffloadLabel renders the "N offloadable now" decision-support line
// (friction-log F17) or a note that the volume has no offload policy.
func OffloadLabel(o OffloadReadiness) string {
	if !o.Applicable {
		return "offload: no policy"
	}
	if o.Pending {
		return "offloadable now: no current count"
	}
	return fmt.Sprintf("offloadable now: %s (%d files) of %s present (%d files)",
		HumanBytes(o.OffloadableBytes), o.OffloadableFiles,
		HumanBytes(o.PresentBytes), o.PresentFiles)
}

// ConfigDriftLabel renders the standing config-drift latch (F9): the one
// sentence both surfaces print, followed by the file it is about and how
// long the drift has stood. The wording is the store's — chosen there from
// what the agent managed to do about the edit — so the CLI, the TUI, the
// agent's log line, and the audit trail all say it identically.
func ConfigDriftLabel(d ConfigDrift) string {
	return fmt.Sprintf("%s (%s, noticed %s ago)",
		store.ConfigDriftMessageFor(d.PendingKeys, d.ApplyError), d.Path, HumanAge(d.Since))
}

// TrafficLight maps a level to the green/amber/red word the CLI summary
// line and the surfaces' headers use. Neutral reads as green — no problem
// to report.
func TrafficLight(l Level) string {
	switch l {
	case LevelWarn:
		return "amber"
	case LevelCritical:
		return "red"
	default:
		return "green"
	}
}
