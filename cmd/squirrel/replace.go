package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// newReplaceCmd returns `squirrel replace <volume> <path>...`: give an edited
// version the name of its original, on every machine.
func newReplaceCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "replace <volume> <path>...",
		Short: "Make an edited version of a file the one under the file's name, on every machine",
		Long: `Put an edited version in the place of its original, on a laptop: the original
moves to the folder's history, and a sync carries the change to every machine.

A path names an edited version, its original where one version lies beside it, or
a folder. More than one file is only listed, until --yes.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runReplace(cmd, args[0], args[1:], yes)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "replace more than one file")
	return cmd
}

func runReplace(cmd *cobra.Command, volumeName string, paths []string, yes bool) error {
	cfg, vol, s, err := openFolder(cmd, volumeName)
	if err != nil {
		return err
	}
	defer s.Close()
	syncs, err := deleteThrough(cmd.Context(), s, cfg, vol)
	if err == nil && len(syncs) == 0 {
		err = fmt.Errorf("replace in %s refused: run it on a laptop, which syncs %s to a hub", vol.Name, vol.Name)
	}
	if err != nil {
		return err
	}
	pairs, left, err := sync.PairToReplace(cmd.Context(), s, vol, paths)
	if err != nil {
		return err
	}
	printLeft(cmd.OutOrStdout(), left)
	switch {
	case len(pairs) == 0:
		return notReplaced(len(left))
	case !yes && len(pairs)+len(left) > 1:
		printReplaced(cmd, pairs, "would take")
		fmt.Fprintln(cmd.OutOrStdout(), "Nothing is changed. Each file is checked right before it is replaced: run the command again with --yes.")
		return notReplaced(len(left))
	}
	return errors.Join(replaceAndCarry(cmd, cfg, s, vol, syncs, pairs), notReplaced(len(left)))
}

func replaceAndCarry(cmd *cobra.Command, cfg *config.Config, s *store.Store, vol *config.Volume, syncs []sync.Pair, pairs []sync.Replacement) error {
	hubs := make([]*config.Node, len(syncs))
	for i, pair := range syncs {
		hubs[i] = pair.Node
	}
	done, left, failed := sync.Replace(cmd.Context(), s, vol, hubs, pairs, ackOperator())
	printReplaced(cmd, done, "takes")
	printLeft(cmd.OutOrStdout(), left)
	failed = errors.Join(failed, notReplaced(len(pairs)-len(done)))
	if len(done) > 0 {
		_, err := index.Index(cmd.Context(), s, vol.Path, index.Options{Name: vol.Name, Shallow: true, Ignored: vol.Ignored})
		if err == nil {
			err = syncPairs(cmd, cfg, s, syncs, false, sync.Options{})
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("replaced on this machine. `squirrel index %[1]s` and `squirrel sync %[1]s` carry it on. Where another version had reached the hub first, yours is beside it again, and `squirrel replace` puts it under the name: %[2]w", vol.Name, err))
		}
	}
	return failed
}

func printReplaced(cmd *cobra.Command, pairs []sync.Replacement, takes string) {
	for _, pair := range pairs {
		fmt.Fprintf(cmd.OutOrStdout(), "%s %s the place of %s\n", sync.Printable(pair.Edited), takes, sync.Printable(pair.Original))
	}
}

func notReplaced(n int) error {
	if n > 0 {
		return fmt.Errorf("%d of the named files or paths were not replaced", n)
	}
	return nil
}
