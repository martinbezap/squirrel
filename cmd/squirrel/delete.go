package main

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sync"
)

// newDeleteCmd returns `squirrel delete <volume> <path>...`: on a hub, delete
// files there and with their next sync on every machine.
func newDeleteCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "delete <volume> <path>...",
		Short: "Delete files from the hub, and with their next sync from every machine",
		Long: `On the hub, delete files of a folder: each goes to the folder's history there,
and every other machine removes its copy with its next sync. A path names a file
or a folder with everything below it, relative to the volume; "." names all.

A file that you remove on the hub in any other way counts as lost and comes back.
On a machine that is no hub, delete files as usual.`,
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

	rep, err := agent.Delete(cmd.Context(), s, vol, agent.DeleteOptions{Paths: paths, Operator: ackOperator(), DryRun: dryRun})
	printDeleteReport(cmd.OutOrStdout(), vol, rep, dryRun)
	if err != nil {
		return err
	}
	if n := len(rep.Left) + len(rep.Missed); n > 0 {
		return fmt.Errorf("%d of the named files or paths were not deleted", n)
	}
	return nil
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
	for _, path := range rep.Missed {
		fmt.Fprintf(out, "%s: the index of %s has no file there\n", sync.Printable(path), vol.Name)
	}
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
