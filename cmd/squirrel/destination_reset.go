package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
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

Use it to recover a wrecked or repointed destination — e.g. after wiping the
remote root, or pointing an existing destination name at a fresh root, where
the layout guard would otherwise refuse on name-keyed run history alone.

This clears derived state only. The runs table and the append-only durability
advance log are untouched, so the audit trail survives; the reset is itself
recorded as an audit run. The remote bytes are not deleted — wipe or repoint
the remote root separately if you want the destination genuinely empty.

A sync sends only files that are on this machine. The reset therefore refuses,
with --yes too, while the destination has offloaded files that nothing else is
proven to hold. Restore them first; --forget-offloaded gives them up.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDestinationReset(cmd, args[0], flags)
		},
	}
	cmd.Flags().BoolVar(&flags.yes, "yes", false, "confirm the reset; required to actually clear recorded state")
	cmd.Flags().BoolVar(&flags.dryRun, "dry-run", false, "print what would be cleared without changing anything")
	cmd.Flags().BoolVar(&flags.forgetOffloaded, "forget-offloaded", false, "reset although offloaded files that can't be restored are forgotten with it")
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
		return fmt.Errorf("unknown destination %q (declare it in %s); destination reset clears a destination's recorded state — a peer node's durability assertions are revoked separately", name, cfg.Path)
	}

	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	counts, err := s.CountDestinationRecordedState(cmd.Context(), name)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if counts.Empty() {
		fmt.Fprintf(out, "destination %q has no recorded state — nothing to reset\n", name)
		return nil
	}
	forgotten, err := findOffloadedOnlyOn(cmd.Context(), s, cfg, name)
	if err != nil {
		return err
	}
	refused := len(forgotten) > 0 && !flags.forgetOffloaded
	if flags.dryRun || refused || !flags.yes {
		printResetPreview(out, name, counts, flags.dryRun || refused)
		printOffloadedOnly(out, name, forgotten)
		return resetRefusal(out, cfg, name, forgotten, flags, refused)
	}

	runID, cleared, err := s.ResetDestination(cmd.Context(), name, countOffloaded(forgotten))
	if err != nil {
		return err
	}
	printOffloadedOnly(out, name, forgotten)
	printResetResult(out, name, cleared, runID)
	return nil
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
func printResetResult(out io.Writer, name string, c store.DestinationResetCounts, runID int64) {
	fmt.Fprintf(out, "reset destination %q (run %d):\n", name, runID)
	printResetCounts(out, c)
	fmt.Fprintf(out, "next: the next sync re-uploads to %q; for a mirror layout, wipe or repoint the remote root so the layout guard sees a fresh start\n", name)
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
	files  []store.FileRow
}

// findOffloadedOnlyOn walks every volume of the index, in the config or not,
// for offloaded files the destination holds by the index and nothing else is
// proven to hold.
func findOffloadedOnlyOn(ctx context.Context, s *store.Store, cfg *config.Config, name string) ([]offloadedOnly, error) {
	volumes, err := s.ListVolumes(ctx)
	if err != nil {
		return nil, err
	}
	var out []offloadedOnly
	for _, v := range volumes {
		opts := offload.UnheldOptions{VolumeID: v.ID, Destinations: cfg.Destinations, Without: name}
		if declared, ok := cfg.Volumes[v.Name]; ok {
			opts.Require = declared.OffloadRequires
		}
		unheld, err := offload.Unheld(ctx, s, opts)
		if err != nil {
			return nil, fmt.Errorf("check the offloaded files of volume %q: %w", v.Name, err)
		}
		found := offloadedOnly{volume: v}
		for _, row := range unheld {
			holds, err := destinationHolds(ctx, s, cfg.Destinations[name], v.ID, row)
			if err != nil {
				return nil, err
			}
			if holds {
				found.files = append(found.files, row)
			}
		}
		if len(found.files) > 0 {
			out = append(out, found)
		}
	}
	return out, nil
}

// destinationHolds reports whether the index says the destination holds the
// row's content: by an upload record, or for a kopia repository, of which
// squirrel records none, by a vector that covers the file.
func destinationHolds(ctx context.Context, s *store.Store, dest *config.Destination, volumeID int64, row store.FileRow) (bool, error) {
	if dest.Verifiable() {
		return s.DestinationRecordsContent(ctx, row.ContentID, dest.Name)
	}
	reset, err := s.LatestDestinationResetRunID(ctx, dest.Name)
	if err != nil || row.StatusChangedRunID.Int64 < reset {
		return false, err
	}
	originNode, originRun, err := contentOrigin(ctx, s, volumeID, row)
	if err != nil {
		return false, err
	}
	vector, err := s.ListDestinationRunIDs(ctx, volumeID, dest.Name)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(vector, func(c store.DestinationRunID) bool {
		return c.OriginNodeID == originNode && c.OriginRunID >= originRun
	}), nil
}

// contentOrigin is the (node, run) coordinate the durability vectors count the
// row's content under.
func contentOrigin(ctx context.Context, s *store.Store, volumeID int64, row store.FileRow) (int64, int64, error) {
	if row.OriginNodeID.Valid && row.OriginRunID.Valid {
		return row.OriginNodeID.Int64, row.OriginRunID.Int64, nil
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return 0, 0, err
	}
	introduced, err := s.ContentIntroductionRunID(ctx, volumeID, row.ContentID)
	return self.ID, introduced, err
}

func countOffloaded(forgotten []offloadedOnly) int {
	var n int
	for _, l := range forgotten {
		n += len(l.files)
	}
	return n
}

// offloadedPathsShown bounds the paths a reset lists per volume.
const offloadedPathsShown = 5

// printOffloadedOnly names what the reset forgets of the offloaded files:
// the total count and size, then each volume with its first paths.
func printOffloadedOnly(out io.Writer, name string, forgotten []offloadedOnly) {
	if len(forgotten) == 0 {
		return
	}
	var bytes int64
	for _, l := range forgotten {
		for _, f := range l.files {
			bytes += f.SizeBytes
		}
	}
	fmt.Fprintf(out, "%d offloaded file(s), %s, are on %q and nothing else is proven to hold them:\n", countOffloaded(forgotten), humanBytes(bytes), name)
	for _, l := range forgotten {
		fmt.Fprintf(out, "  volume %s: %d file(s)\n", l.volume.Name, len(l.files))
		for _, f := range l.files[:min(len(l.files), offloadedPathsShown)] {
			fmt.Fprintf(out, "    %s\n", f.Path)
		}
		if more := len(l.files) - offloadedPathsShown; more > 0 {
			fmt.Fprintf(out, "    … and %d more\n", more)
		}
	}
}

// offloadedWayOut is how to reset without losing the files, volume by volume,
// and what to do when they can't be restored.
func offloadedWayOut(cfg *config.Config, name string, forgotten []offloadedOnly) string {
	var b strings.Builder
	b.WriteString("Restore them first:\n")
	for _, l := range forgotten {
		declared, ok := cfg.Volumes[l.volume.Name]
		switch {
		case !ok:
			fmt.Fprintf(&b, "  declare [volumes.%s] in %s, with path = %q and sync_to = [%q], then:\n", l.volume.Name, cfg.Path, l.volume.Path, name)
		case cfg.Destinations[name].Verifiable() && !slices.Contains(declared.SyncTo, name):
			fmt.Fprintf(&b, "  add %q to sync_to of volume %q in %s, then:\n", name, l.volume.Name, cfg.Path)
		}
		if cfg.Destinations[name].Verifiable() {
			fmt.Fprintf(&b, "  squirrel restore %s --from %s --in-place\n", l.volume.Name, name)
		} else {
			fmt.Fprintf(&b, "  restore those of volume %s with `kopia snapshot restore`, from a snapshot taken before they were offloaded\n", l.volume.Name)
		}
		fmt.Fprintf(&b, "  squirrel index %s\n", l.volume.Name)
	}
	b.WriteString("Then run the reset again. Only when they can't be restored, add --forget-offloaded.\n")
	return b.String()
}
