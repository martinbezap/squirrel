package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// newDestinationResetCmd returns `squirrel destination reset <destination>`:
// the explicit operator verb that forgets a destination's recorded upload and
// durability state so the next sync treats it as fresh (friction log F20).
// It is a *change* command in the ux-principles sense — weighty and
// irreversible in effect — so it defaults to refusing, offers a --dry-run
// preview, and requires an explicit --yes to proceed. The runs table and the
// append-only durability advance log are preserved; the reset itself is
// recorded as an audit run.
func newDestinationResetCmd() *cobra.Command {
	var flags resetFlags
	cmd := &cobra.Command{
		Use:   "reset <destination>",
		Short: "Forget a destination's recorded upload and durability state (audit-preserving)",
		Long: `Forget everything the index records about a destination's remote state:
its per-content and per-pack upload ledgers, its live durability vector, and
its push-freshness maxima. The next sync then treats the destination as fresh
and re-uploads.

Use it to recover a wrecked or repointed destination — e.g. a wiped remote
root, or an existing destination name pointed at a fresh root, where the layout
guard would otherwise refuse on name-keyed run history alone. When the right
root or the missing files can be put back, do that and run "squirrel verify"
instead: it keeps every record. Otherwise run this reset, which names the
offloaded files to restore first, and how, and then sync each volume with
--init. An older version's mirror and a kopia repository keep no record per
file, so the reset counts every offloaded file of a volume pushed there.

This clears derived state only. The runs table and the append-only durability
advance log are untouched, so the audit trail survives; the reset is itself
recorded as an audit run. The remote bytes are not deleted. To start over, reset
first, because the reset names the offloaded files that exist only there, and
only then move the files at the root away or point at a new one. A mirror needs
that before the next sync, which is refused while a volume's folder there still
holds files.

A sync sends only files that are on this machine. The reset therefore refuses,
with --yes too, while the destination has offloaded files that nothing else is
proven to hold, and prints the commands that restore them. Those need the config
to name the type, root and layout that hold them. A file is held elsewhere when
this machine still has its content or another destination has a verified record
of it that offload would accept; a copy on another machine doesn't count.
--forget-offloaded gives the files up; keep the old root then, because it may
hold their only copy. Files with a tombstone are given up already and are not
listed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDestinationReset(cmd, args[0], flags)
		},
	}
	cmd.Flags().BoolVar(&flags.yes, "yes", false, "confirm the reset; required to actually clear recorded state")
	cmd.Flags().BoolVar(&flags.dryRun, "dry-run", false, "print what would be cleared, with every offloaded path at risk, without changing anything")
	cmd.Flags().BoolVar(&flags.forgetOffloaded, "forget-offloaded", false, "reset although the listed offloaded files are forgotten with it")
	return cmd
}

type resetFlags struct {
	yes, dryRun, forgetOffloaded bool
}

func runDestinationReset(cmd *cobra.Command, name string, flags resetFlags) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	if _, ok := cfg.Destinations[name]; !ok {
		return fmt.Errorf("unknown destination %q (declare it in %s); destination reset clears a destination's recorded state", name, cfg.Path)
	}

	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	if flags.yes && !flags.dryRun {
		release, err := holdDestination(cmd.Context(), s, name)
		if err != nil {
			return fmt.Errorf("refusing to reset %q: %w", name, err)
		}
		defer release()
	}

	counts, err := s.CountDestinationRecordedState(cmd.Context(), name)
	if err != nil {
		return err
	}
	forgotten, unrecorded, err := findOffloadedOnlyOn(cmd.Context(), s, cfg, name)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if counts.Empty() && len(forgotten) == 0 {
		fmt.Fprintf(out, "destination %q has no recorded state — nothing to reset\n", name)
		return nil
	}
	refused := len(forgotten) > 0 && !flags.forgetOffloaded
	if flags.dryRun || refused || !flags.yes {
		printResetPreview(out, name, counts, flags.dryRun || refused)
		limit, cut := previewPaths(flags.dryRun)
		printOffloadedOnly(out, name, forgotten, limit, cut)
		printUnrecorded(out, name, unrecorded, len(forgotten) > 0)
		return resetRefusal(out, cfg, name, forgotten, flags, refused)
	}

	runID, cleared, err := s.ResetDestination(cmd.Context(), name)
	if err != nil {
		return err
	}
	printOffloadedOnly(out, name, forgotten, offloadedPathsShown, "")
	printUnrecorded(out, name, unrecorded, len(forgotten) > 0)
	printResetResult(out, name, cleared, runID, len(forgotten) > 0)
	for _, l := range forgotten {
		fmt.Fprintf(out, "To accept that these files are gone forever: `squirrel tombstone %s`\n", l.volume.Name)
	}
	return nil
}

// holdDestination keeps every offload, which relies on a destination's records,
// checks of this one and mirror syncs to it out until release.
func holdDestination(ctx context.Context, s *store.Store, name string) (release func(), err error) {
	volumes, err := s.ListVolumes(ctx)
	if err != nil {
		return nil, err
	}
	var locks []io.Closer
	release = func() {
		for _, lock := range locks {
			_ = lock.Close()
		}
	}
	take := func(running string, heldBy error, lock io.Closer, err error) error {
		switch {
		case errors.Is(err, heldBy):
			return fmt.Errorf("%s; wait until it has ended, or end its process, then run this command again", running)
		case err == nil:
			locks = append(locks, lock)
		}
		return err
	}
	const hungAgent = " (if it is the agent and the disk hung, restart the agent)"
	offloads, err := s.LockOffloads(false)
	err = take("an offload or another destination reset is running", store.ErrOffloadsHeld, offloads, err)
	if err == nil {
		check, lockErr := s.LockVerify(name)
		err = take("a check of this destination is running"+hungAgent, store.ErrVerifyRunning, check, lockErr)
	}
	for _, v := range volumes {
		if err == nil {
			tree, lockErr := s.LockSync(v.Name, name)
			err = take(fmt.Sprintf("a sync of volume %q to it is running", v.Name)+hungAgent, store.ErrSyncLocked, tree, lockErr)
		}
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// resetRefusal ends a reset that changes nothing: an error says why, and a
// dry run reports an offloaded-files refusal without failing.
func resetRefusal(out io.Writer, cfg *config.Config, name string, forgotten []offloadedOnly, flags resetFlags, refused bool) error {
	switch {
	case refused && flags.dryRun:
		fmt.Fprintf(out, "the reset would refuse. %s", offloadedWayOut(cfg, name, forgotten))
		return nil
	case refused:
		return fmt.Errorf("refusing to reset %q: it would forget %d offloaded file(s) that nothing else is proven to hold. %s",
			name, countOffloaded(forgotten), offloadedWayOut(cfg, name, forgotten))
	case flags.dryRun:
		return nil
	default:
		return fmt.Errorf("refusing to clear recorded state without confirmation; re-run with --yes (or --dry-run to preview)")
	}
}

// printResetPreview renders the per-category counts that a reset would clear.
// dryRun toggles only the leading verb so the same table serves the --dry-run
// preview, a refused reset and the confirmation gate.
func printResetPreview(out io.Writer, name string, c store.DestinationResetCounts, dryRun bool) {
	prefix := "reset would clear"
	if !dryRun {
		prefix = "this will clear"
	}
	fmt.Fprintf(out, "%s destination %q recorded state:\n", prefix, name)
	printResetCounts(out, c)
	fmt.Fprintln(out, "  (runs history and the durability advance log are preserved; remote bytes are untouched)")
}

// printResetResult renders the loud confirmation after a reset ran, naming
// the audit run that recorded it and what to do next.
func printResetResult(out io.Writer, name string, c store.DestinationResetCounts, runID int64, gaveUpFiles bool) {
	fmt.Fprintf(out, "reset destination %q (run %d):\n", name, runID)
	printResetCounts(out, c)
	fmt.Fprintf(out, "next: the next sync re-uploads to %q.", name)
	if gaveUpFiles {
		fmt.Fprint(out, " The old root may hold the only copy of the files given up, so keep it.")
	}
	fmt.Fprintln(out, " For a mirror layout, before that sync move the files at its root away or point it at a new one: a sync over files left in place is refused.")
}

func printResetCounts(out io.Writer, c store.DestinationResetCounts) {
	fmt.Fprintf(out, "  upload records: %d objects, %d packs, %d mirror paths\n", c.RemoteObjects, c.RemotePacks, c.RemotePaths)
	fmt.Fprintf(out, "  durability vector: %d component(s)\n", c.VectorComponents)
	fmt.Fprintf(out, "  push freshness: %d row(s)\n", c.FreshnessRows)
}

// offloadedOnly is one volume's offloaded files that a reset of a destination
// would forget while nothing else is proven to hold them.
type offloadedOnly struct {
	volume store.Volume
	files  []offload.UnheldFile
}

// findOffloadedOnlyOn walks every volume of the index, in the config or not,
// for offloaded files nothing but the destination is proven to hold. It returns
// those the destination holds, or may hold, by the index, and counts the rest.
func findOffloadedOnlyOn(ctx context.Context, s *store.Store, cfg *config.Config, name string) (recorded []offloadedOnly, unrecorded int, err error) {
	volumes, err := s.ListVolumes(ctx)
	if err != nil {
		return nil, 0, err
	}
	keyRefusal, err := status.KeyRefusal(ctx, s, keys.Path(cfg.Path))
	if err != nil {
		return nil, 0, err
	}
	for _, v := range volumes {
		unheld, err := offload.Unheld(ctx, s, offload.UnheldOptions{VolumeID: v.ID, Destinations: cfg.Destinations, Without: name, KeyRefusal: keyRefusal})
		if err != nil {
			return nil, 0, fmt.Errorf("check the offloaded files of volume %q: %w", v.Name, err)
		}
		mayHold, err := s.DestinationMayHoldUnrecorded(ctx, v.ID, name)
		if err != nil {
			return nil, 0, err
		}
		found := offloadedOnly{volume: v}
		for _, row := range slices.DeleteFunc(unheld, tombstoned) {
			holds := mayHold
			if !holds {
				if holds, err = s.DestinationRecordsContent(ctx, row.ContentID, name); err != nil {
					return nil, 0, err
				}
			}
			if holds {
				found.files = append(found.files, row)
			} else {
				unrecorded++
			}
		}
		if len(found.files) > 0 {
			recorded = append(recorded, found)
		}
	}
	return recorded, unrecorded, nil
}

func tombstoned(f offload.UnheldFile) bool { return f.TombstonedAtNs != 0 }

func countOffloaded(forgotten []offloadedOnly) int {
	var n int
	for _, l := range forgotten {
		n += len(l.files)
	}
	return n
}

// offloadedPathsShown bounds the paths a reset lists per volume, except in a
// dry run.
const offloadedPathsShown = 5

// previewPaths is how many paths per volume a preview lists, and what it says
// about the ones it cuts.
func previewPaths(dryRun bool) (limit int, cut string) {
	if dryRun {
		return math.MaxInt, ""
	}
	return offloadedPathsShown, "; --dry-run lists all of them"
}

// printOffloadedOnly names what the reset forgets of the offloaded files:
// the total count and size, then each volume with its first paths, up to limit.
// cut ends the line that counts the rest.
func printOffloadedOnly(out io.Writer, name string, forgotten []offloadedOnly, limit int, cut string) {
	if len(forgotten) == 0 {
		return
	}
	var bytes int64
	for _, l := range forgotten {
		for _, f := range l.files {
			bytes += f.SizeBytes
		}
	}
	fmt.Fprintf(out, "%d offloaded file(s), %s, may be on %q, and nothing else is proven to hold them:\n", countOffloaded(forgotten), humanBytes(bytes), name)
	for _, l := range forgotten {
		fmt.Fprintf(out, "  volume %s: %d file(s)\n", l.volume.Name, len(l.files))
		for _, f := range l.files[:min(len(l.files), limit)] {
			fmt.Fprintf(out, "    %s\n", f.Path)
		}
		if more := len(l.files) - limit; more > 0 {
			fmt.Fprintf(out, "    … and %d more%s\n", more, cut)
		}
	}
	printKeyRefused(out, forgotten)
}

// printKeyRefused says, per destination and reason, for how many of the listed
// files keys keep a verified record from counting.
func printKeyRefused(out io.Writer, forgotten []offloadedOnly) {
	files := map[offload.KeyRefused]int{}
	for _, l := range forgotten {
		for _, f := range l.files {
			for _, refused := range f.KeyRefused {
				files[refused]++
			}
		}
	}
	byDestination := func(a, b offload.KeyRefused) int {
		return cmp.Or(cmp.Compare(a.Destination, b.Destination), cmp.Compare(a.Summary, b.Summary))
	}
	for _, r := range slices.SortedFunc(maps.Keys(files), byDestination) {
		fmt.Fprintf(out, "%q doesn't count for %d of them: the stored copy %s; %s\n", r.Destination, files[r], r.Summary, r.Advice)
	}
}

// printUnrecorded counts the offloaded files without a proven holder that the
// destination has no record of, such as those only on another machine or
// recorded under another name.
func printUnrecorded(out io.Writer, name string, files int, afterAList bool) {
	if files == 0 {
		return
	}
	more := ""
	if afterAList {
		more = "more "
	}
	fmt.Fprintf(out, "%d %soffloaded file(s) are not recorded on %q, and no other destination is proven to hold them; this reset changes nothing for them.\n", files, more, name)
}

// writeFolderAway says what to do before the commands of a volume whose path
// doesn't carry its marker: an empty mount point, another disk or a lost folder.
func writeFolderAway(b *strings.Builder, v store.Volume, destination string) {
	fmt.Fprintf(b, "  %s isn't the folder of volume %q at the moment (missing, empty or another one): mount it or put it back first.\n", v.Path, v.Name)
	fmt.Fprintf(b, "  If it is lost, run `squirrel restore %s --from %s --to <new folder>`, remove an empty folder at %s, move the new one there and only then run `squirrel index %s`: an index of an empty folder marks every file missing.\n", v.Name, destination, v.Path, v.Name)
	b.WriteString("  With the folder in place:\n")
}

// offloadedWayOut is how to reset without losing the files, volume by volume,
// and when to give them up.
func offloadedWayOut(cfg *config.Config, name string, forgotten []offloadedOnly) string {
	var b strings.Builder
	if cfg.Destinations[name].Type == "kopia" {
		b.WriteString("Bring them back first with kopia itself, because `squirrel restore` can't read a kopia repository (see the kopia layout page):\n")
	} else {
		b.WriteString("Restore them first, with the config naming the type, root and layout that hold them:\n")
	}
	closing := "Then run the reset again. Only when they can't be restored, add --forget-offloaded.\n"
	for _, l := range forgotten {
		if machines := syncedMachines(cfg, l.volume.Name); len(machines) > 0 {
			fmt.Fprintf(&b, "  squirrel doesn't count copies on other machines here, so check that %s has the files of volume %q and then go on with --forget-offloaded, or restore them first with these commands.\n",
				strings.Join(machines, " or "), l.volume.Name)
			closing = "Then run the reset again. --forget-offloaded gives up the listed files of every volume, so add it only when each of them can't be restored or is checked to be on another machine.\n"
		}
		writeRestore(&b, cfg, name, l.volume)
	}
	b.WriteString(closing)
	return b.String()
}

// syncedMachines quotes, in order, the [nodes] in the volume's sync_to.
func syncedMachines(cfg *config.Config, volume string) []string {
	declared, ok := cfg.Volumes[volume]
	if !ok {
		return nil
	}
	var out []string
	for _, target := range declared.SyncTo {
		if _, ok := cfg.Nodes[target]; ok {
			out = append(out, strconv.Quote(target))
		}
	}
	slices.Sort(out)
	return out
}

// writeRestore writes how to bring the volume's files back from the
// destination, after what the config and the folder need first.
func writeRestore(b *strings.Builder, cfg *config.Config, name string, v store.Volume) {
	if cfg.Destinations[name].Type == "kopia" {
		fmt.Fprintf(b, "  put them back into %s from a snapshot that still has them, then run `squirrel index %s`\n", v.Path, v.Name)
		return
	}
	writeRestoreConfig(b, cfg, name, v)
	if volmark.Validate(v.Path, v.Name) != nil {
		writeFolderAway(b, v, name)
	}
	fmt.Fprintf(b, "  squirrel index %s\n", v.Name)
	fmt.Fprintf(b, "  squirrel restore %s --from %s --in-place\n", v.Name, name)
	fmt.Fprintf(b, "  squirrel index %s\n", v.Name)
}

// writeRestoreConfig writes what the config needs before the volume can be
// restored from the destination.
func writeRestoreConfig(b *strings.Builder, cfg *config.Config, name string, v store.Volume) {
	declared, ok := cfg.Volumes[v.Name]
	switch {
	case !ok:
		fmt.Fprintf(b, "  declare [volumes.%s] in %s, with path = %q and sync_to = [%q], then:\n", v.Name, cfg.Path, v.Path, name)
	case !slices.Contains(declared.SyncTo, name):
		fmt.Fprintf(b, "  add %q to sync_to of volume %q in %s, then:\n", name, v.Name, cfg.Path)
	}
}
