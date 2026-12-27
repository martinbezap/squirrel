package main

import (
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sync"
)

// unfinishedRestoreWarning is what to tell an operator whose restore stopped
// part way.
const unfinishedRestoreWarning = "Until then keep the agent stopped and don't run " +
	"`squirrel index` and then `squirrel sync`: that records the files not yet restored as missing, and they stay out. " +
	"If a file can't be brought back at all, restore the rest and then run `squirrel index`, which records it as missing unless it is offloaded"

// newRestoreCmd returns the `squirrel restore <volume>` cobra command. By
// default it restores to the volume's declared path, overwriting whatever
// is there on a hash mismatch. Use --to to point at a scratch directory.
// --from names a destination or a machine under [nodes]; the two share one
// namespace (config validation enforces uniqueness).
func newRestoreCmd() *cobra.Command {
	var (
		from    string
		to      string
		dryRun  bool
		inPlace bool
	)
	cmd := &cobra.Command{
		Use:   "restore <volume> [path...]",
		Short: "Pull a volume, or named files and folders of it, back from a destination or another machine",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rep, err := runRestore(cmd, args[0], from, sync.RestoreOptions{
				ToPath:  to,
				DryRun:  dryRun,
				InPlace: inPlace,
				Paths:   args[1:],
			})
			if err != nil && rep.InPlace && len(args) == 1 {
				return fmt.Errorf("%w — run it again with --in-place. %s", err, unfinishedRestoreWarning)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "destination, or machine under [nodes], to pull from (default: the volume's only sync_to entry)")
	cmd.Flags().StringVar(&to, "to", "", "local target path (default: the volume's declared path)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview what the restore would fetch without transferring")
	cmd.Flags().BoolVar(&inPlace, "in-place", false, "permit restore against a non-empty live vol.Path")
	return cmd
}

// runRestore restores one volume and prints its report, which it returns for
// the caller to judge what a failed run left behind.
func runRestore(cmd *cobra.Command, volumeName, fromName string, opts sync.RestoreOptions) (sync.Report, error) {
	var none sync.Report
	cfg, err := requireConfig(cmd)
	if err != nil {
		return none, err
	}
	vol, ok := cfg.Volumes[volumeName]
	if !ok {
		return none, fmt.Errorf("unknown volume %q (declare it in %s)", volumeName, cfg.Path)
	}
	dest, node, err := restoreFrom(cfg, vol, fromName)
	if err != nil {
		return none, err
	}

	s, err := openStore(cmd, cfg)
	if err != nil {
		return none, err
	}
	defer s.Close()

	var rep sync.Report
	var runErr error
	if node != nil {
		rep, runErr = sync.RestoreFromNode(cmd.Context(), s, vol, node, opts)
	} else {
		rep, runErr = sync.Restore(cmd.Context(), s, vol, dest, opts)
	}
	// Restore pulls destination → local, so flip the arrow: the sync-shaped
	// "volume → destination" would misreport the byte-flow direction.
	printSyncReport(cmd.OutOrStdout(), rep, runErr, true)
	if runErr != nil || rep.Status != "success" {
		return rep, fmt.Errorf("restore did not complete cleanly")
	}
	return rep, nil
}

// restoreFrom is the destination or the machine a restore of vol pulls from:
// the one from names, else the volume's only sync_to entry. A destination has
// to be in sync_to; a machine need not be.
func restoreFrom(cfg *config.Config, vol *config.Volume, from string) (*config.Destination, *config.Node, error) {
	if from == "" {
		if len(vol.SyncTo) == 0 {
			return nil, nil, fmt.Errorf("volume %q has no sync_to entry — name what to restore from with --from", vol.Name)
		}
		if len(vol.SyncTo) > 1 {
			return nil, nil, fmt.Errorf("volume %q has multiple destinations or machines in sync_to (%v) — pick one by name via --from", vol.Name, vol.SyncTo)
		}
		from = vol.SyncTo[0]
	}
	if node, ok := cfg.Nodes[from]; ok {
		return nil, node, nil
	}
	dest, ok := cfg.Destinations[from]
	if !ok {
		return nil, nil, fmt.Errorf("--from %q names neither a destination nor a machine under [nodes] in %s", from, cfg.Path)
	}
	if !slices.Contains(vol.SyncTo, from) {
		return nil, nil, fmt.Errorf("destination %q is not in sync_to for volume %q", from, vol.Name)
	}
	return dest, nil, nil
}
