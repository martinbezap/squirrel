package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// newDeleteCmd returns `squirrel delete <volume> <path>...`: delete files on a
// hub, and with their next sync on every machine.
func newDeleteCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "delete <volume> <path>...",
		Short: "Delete files from the hub, and with their next sync from every machine",
		Long: `Delete files of a folder: each goes to the folder's history on the hub, and
every other machine removes its copy with its next sync. A path names a file or a
folder with everything below it, relative to the volume; "." names all.

On a machine which syncs the folder to a hub, the command syncs, has the hub
delete the named files, and syncs again to remove them here. It leaves a file
that was never synced, or that has changed since.

A file that you remove on the hub in any other way counts as lost and comes back.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDelete(cmd, args[0], args[1:], dryRun)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "list what would be deleted without deleting anything")
	return cmd
}

func runDelete(cmd *cobra.Command, volumeName string, paths []string, dryRun bool) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	vol, ok := cfg.Volumes[volumeName]
	if !ok {
		return fmt.Errorf("unknown volume %q (declare it in %s)", volumeName, cfg.Path)
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	pairs, err := deleteThrough(cmd.Context(), s, cfg, vol)
	if err != nil {
		return err
	}
	if len(pairs) > 0 {
		return runDeleteThrough(cmd, s, cfg, pairs, paths, dryRun)
	}
	rep, err := agent.Delete(cmd.Context(), s, vol, agent.DeleteOptions{Paths: paths, Operator: ackOperator(), DryRun: dryRun})
	printDeleteReport(cmd.OutOrStdout(), vol, rep, dryRun)
	if err != nil {
		return err
	}
	return notAllDeleted(len(rep.Left) + len(rep.Missed))
}

func notAllDeleted(n int) error {
	if n > 0 {
		return fmt.Errorf("%d of the named files or paths were not deleted", n)
	}
	return nil
}

// deleteThrough returns the machines which delete for this one: those it syncs
// vol to, where no machine syncs vol to it. It is empty where the files are
// deleted here.
func deleteThrough(ctx context.Context, s *store.Store, cfg *config.Config, vol *config.Volume) ([]sync.Pair, error) {
	volume, err := s.GetVolumeByName(ctx, vol.Name)
	if store.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if receives, err := s.ReceivesSyncs(ctx, volume.ID); err != nil || receives {
		return nil, err
	}
	var pairs []sync.Pair
	for _, name := range vol.SyncTo {
		if node, ok := cfg.Nodes[name]; ok {
			pairs = append(pairs, sync.Pair{Volume: vol, Node: node})
		}
	}
	return pairs, nil
}

func runDeleteThrough(cmd *cobra.Command, s *store.Store, cfg *config.Config, pairs []sync.Pair, paths []string, dryRun bool) error {
	opts := sync.Options{DryRun: dryRun}
	if !dryRun {
		opts.Snapshot = sync.NewSnapshotter(s, snapshotConfig(cfg, s.Path()))
	}
	rep, err := sync.Delete(cmd.Context(), s, pairs, paths, opts)
	out := cmd.OutOrStdout()
	for _, synced := range rep.Syncs {
		printSyncWarnings(out, synced)
		printSyncFindings(out, synced)
	}
	printDeletedThrough(out, pairs[0].Volume.Name, rep, dryRun)
	if err != nil {
		return err
	}
	return notAllDeleted(len(rep.Left) + len(rep.Missed))
}

func printDeletedThrough(out io.Writer, volume string, rep sync.DeleteResult, dryRun bool) {
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	for _, path := range rep.Deleted {
		fmt.Fprintf(out, "%s  %s\n", verb, sync.Printable(path))
	}
	for _, file := range rep.Left {
		fmt.Fprintf(out, "left  %s: %s\n", sync.Printable(file.Object), file.Message)
	}
	printMissed(out, volume, rep.Missed)
	if dryRun || len(rep.Deleted) == 0 || len(rep.On) == 0 {
		return
	}
	fmt.Fprintf(out, "%d file(s) of %s deleted here and on %s, which keeps them in the history of the folder, %s. "+
		"Every other machine removes its copy with its next sync, and keeps one that it has changed since.\n",
		len(rep.Deleted), volume, strings.Join(rep.On, ", "), sync.HistoryDirName)
}

func printMissed(out io.Writer, volume string, missed []string) {
	for _, path := range missed {
		fmt.Fprintf(out, "%s: the index of %s has no file there\n", sync.Printable(path), volume)
	}
}

func printDeleteReport(out io.Writer, vol *config.Volume, rep agent.DeleteReport, dryRun bool) {
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	for _, file := range rep.Deleted {
		fmt.Fprintf(out, "%s  %s\n", verb, sync.Printable(file.Path))
	}
	for _, file := range rep.Left {
		fmt.Fprintf(out, "left  %s: %s\n", sync.Printable(file.Path), file.Why)
	}
	printMissed(out, vol.Name, rep.Missed)
	if dryRun || len(rep.Deleted) == 0 {
		return
	}
	first := rep.Deleted[0]
	target := filepath.Join(vol.Path, filepath.FromSlash(first.Path))
	fmt.Fprintf(out, "%d file(s) of %s deleted here. Every other machine removes its copy with its next sync, and keeps one that it has changed since.\n",
		len(rep.Deleted), vol.Name)
	fmt.Fprintf(out, "They are kept in the history of the folder, %s. To get one back, copy it to its old place and index the folder, as in:\n",
		filepath.Join(vol.Path, agent.HistoryDirName))
	fmt.Fprintf(out, "  mkdir -p %s && cp -pn %s %s && squirrel index %s\n", shellWord(filepath.Dir(target)),
		shellWord(filepath.Join(vol.Path, filepath.FromSlash(first.Kept))), shellWord(target), vol.Name)
}
