package main

import (
	"errors"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sync"
)

// unfinishedRestoreWarning is what to tell an operator whose restore stopped
// part way.
const unfinishedRestoreWarning = "Until then a folder whose restore is unfinished counts no file as missing " +
	"and passes on no deletion, and `squirrel status` names it"

// notStartedRestoreWarning is what to tell an operator whose whole-computer
// restore stopped before it started on a folder.
const notStartedRestoreWarning = "Until then keep the agent stopped: a folder counts its files as missing " +
	"until its restore has started"

// restoreHelp is the help of `restore`. It starts with the three ways to type it.
const restoreHelp = `  squirrel restore photos 2024/cat.jpg                    one file from the folder ` + "`photos`" + `
  squirrel restore photos                                 a folder
  squirrel restore --whole-computer --from storagebox     a new computer: first the index, then every folder, then the connection to the other machines

A file or folder that you name comes back into a folder that holds files, and
nothing there is replaced: a path that holds other content stays and is named as
failed. --in-place replaces it, and a restore of a whole folder that holds files
needs the flag too. What a restore replaces is kept in the folder, under
.squirrel-restore-history/run-<id>/.

A folder or a file comes back to the path the config gives the folder, or with
--to into another directory, where no file is replaced. It comes from the
folder's only sync_to entry, or from the destination or machine --from names.

--whole-computer is for a computer whose folders are gone. It takes the index
from the destination --from names, restores every folder that syncs there, and
prints the commands that connect the other machines again. Without --execute it
shows that plan and changes nothing.`

// newRestoreCmd returns the `squirrel restore` cobra command. It restores one
// folder, or parts of it, and with --whole-computer a whole computer.
func newRestoreCmd() *cobra.Command {
	var (
		wholeComputer bool
		from          string
		folder        sync.RestoreOptions
		computer      wholeComputerOptions
	)
	cmd := &cobra.Command{
		Use:   "restore <volume> [path...] | --whole-computer --from <destination>",
		Short: "Bring back a file, a folder or a whole computer",
		Long:  restoreHelp,
		Args: func(cmd *cobra.Command, args []string) error {
			return checkRestoreArguments(cmd, args, wholeComputer)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if wholeComputer {
				computer.From = from
				return runWholeComputerRestore(cmd, computer)
			}
			folder.Paths = args[1:]
			return runFolderRestore(cmd, args[0], from, folder)
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "destination, or machine under [nodes], to pull from (default: the volume's only sync_to entry); --whole-computer requires it and takes a destination")
	cmd.Flags().StringVar(&folder.ToPath, "to", "", "local target path (default: the volume's declared path)")
	cmd.Flags().BoolVar(&folder.DryRun, "dry-run", false, "preview what the restore would fetch without transferring")
	cmd.Flags().BoolVar(&folder.InPlace, "in-place", false, "replace files in the volume's folder, keeping the old ones; needed to restore a whole folder that holds files")
	cmd.Flags().BoolVar(&wholeComputer, "whole-computer", false, "restore a whole computer: the index from --from, then every folder that syncs there")
	cmd.Flags().StringVar(&computer.Snapshot, "snapshot", "", "with --whole-computer: index snapshot filename to install (default: the newest found)")
	cmd.Flags().BoolVar(&computer.Execute, "execute", false, "with --whole-computer: carry out the plan instead of only describing it")
	cmd.Flags().BoolVar(&computer.AssumeOK, "yes", false, "with --whole-computer: answer every phase confirmation with yes (for a rehearsed, unattended restore)")
	cmd.Flags().BoolVar(&computer.Force, "force", false, "with --whole-computer: install the index although the new one forgets files it records as offloaded (never while another process has the index open)")
	return cmd
}

// flagRefusal says why a flag doesn't fit and what to type instead.
type flagRefusal struct{ flag, sentence string }

var refusedWithWholeComputer = []flagRefusal{
	{"to", "--whole-computer puts each folder at the path the config gives it, so it takes no --to: leave --to out, or restore one folder into another directory with `squirrel restore <folder> --to <directory>`"},
	{"in-place", "--whole-computer always restores into the folders' own paths, as --in-place does for one folder, so it takes no --in-place: type `squirrel restore --whole-computer --from <destination>`"},
	{"dry-run", "--whole-computer without --execute shows its plan and changes nothing, so it takes no --dry-run: type `squirrel restore --whole-computer --from <destination>`"},
}

var refusedWithoutWholeComputer = []flagRefusal{
	{"snapshot", "--snapshot picks the index copy a whole-computer restore installs, and a restore of a folder or a file installs none: leave --snapshot out, or type `squirrel restore --whole-computer --from <destination> --snapshot <name>`"},
	{"execute", "--execute carries out the plan of a whole-computer restore, and a restore of a folder or a file starts without one: leave --execute out, or type `squirrel restore --whole-computer --from <destination> --execute`"},
	{"yes", "--yes answers the confirmations of a whole-computer restore, and a restore of a folder or a file asks none: leave --yes out, or type `squirrel restore --whole-computer --from <destination> --execute --yes`"},
	{"force", "--force lets a whole-computer restore install an index that forgets offloaded files, and a restore of a folder or a file installs none: leave --force out (--in-place is what replaces files in a folder), or type `squirrel restore --whole-computer --from <destination> --execute --force`"},
}

// checkRestoreArguments refuses flags and arguments that don't fit together.
func checkRestoreArguments(cmd *cobra.Command, args []string, wholeComputer bool) error {
	refusals := refusedWithoutWholeComputer
	if wholeComputer {
		if len(args) > 0 {
			return errors.New("--whole-computer restores every folder, so it takes no folder or file: type `squirrel restore --whole-computer --from <destination>`, or for one folder or file alone `squirrel restore <folder> [path...]`")
		}
		refusals = refusedWithWholeComputer
	}
	for _, r := range refusals {
		if cmd.Flags().Changed(r.flag) {
			return errors.New(r.sentence)
		}
	}
	if !wholeComputer && len(args) == 0 {
		return errors.New("name what to restore: a folder, as in `squirrel restore photos`, or a whole computer, with `squirrel restore --whole-computer --from <destination>`")
	}
	return nil
}

// runFolderRestore restores one folder, or parts of it, and says how to go on
// when an in-place restore stopped part way.
func runFolderRestore(cmd *cobra.Command, volumeName, from string, opts sync.RestoreOptions) error {
	rep, err := runRestore(cmd, volumeName, from, opts)
	if err != nil && rep.UnfinishedRestore != "" {
		return fmt.Errorf("%w — run it again with --in-place. %s", err, unfinishedRestoreWarning)
	}
	return err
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
		opts.SyncNodes = syncNodes(cfg, vol)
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

// syncNodes are the machines under [nodes] which vol syncs to.
func syncNodes(cfg *config.Config, vol *config.Volume) []*config.Node {
	var nodes []*config.Node
	for _, name := range vol.SyncTo {
		if node, ok := cfg.Nodes[name]; ok {
			nodes = append(nodes, node)
		}
	}
	return nodes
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
