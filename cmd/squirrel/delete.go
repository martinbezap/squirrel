package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/syncproto"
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

On a machine which syncs the folder to a hub, the command asks the hub to delete
the named files which this machine has indexed, and then syncs, which removes
them here. A file stays which has other content on the hub.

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
	cfg, vol, s, err := openFolder(cmd, volumeName)
	if err != nil {
		return err
	}
	defer s.Close()

	pairs, err := deleteThrough(cmd.Context(), s, cfg, vol)
	if err != nil {
		return err
	}
	if len(pairs) > 0 {
		return runDeleteThrough(cmd, cfg, s, vol, pairs, paths, dryRun)
	}
	rep, err := agent.Delete(cmd.Context(), s, vol, agent.DeleteOptions{Paths: paths, Operator: ackOperator(), DryRun: dryRun})
	printDeleteReport(cmd.OutOrStdout(), vol, rep, dryRun)
	if err != nil {
		return err
	}
	return notAllDeleted(len(rep.Left) + len(rep.Missed))
}

func openFolder(cmd *cobra.Command, volumeName string) (*config.Config, *config.Volume, *store.Store, error) {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return nil, nil, nil, err
	}
	vol, ok := cfg.Volumes[volumeName]
	if !ok {
		return nil, nil, nil, fmt.Errorf("unknown volume %q (declare it in %s)", volumeName, cfg.Path)
	}
	s, err := openStore(cmd, cfg)
	return cfg, vol, s, err
}

func printLeft(out io.Writer, files []syncproto.LeftFile) {
	for _, file := range files {
		fmt.Fprintf(out, "left  %s: %s\n", sync.Printable(file.Path), sync.Printable(file.Why))
	}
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

// runDeleteThrough asks each machine to delete the named files, and syncs to one
// which did, which removes them here.
func runDeleteThrough(cmd *cobra.Command, cfg *config.Config, s *store.Store, vol *config.Volume, pairs []sync.Pair, paths []string, dryRun bool) error {
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	named, err := sync.SelectToDelete(ctx, s, vol, paths)
	if err != nil {
		return err
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return err
	}
	left := map[string]bool{}
	for _, file := range named.Left {
		left[file.Path] = true
	}
	printLeft(out, named.Left)
	printMissed(out, vol.Name, named.Missed)
	req := syncproto.DeleteRequest{Volume: vol.Name, Node: self.Name, Paths: paths, Files: named.Files, DryRun: dryRun}
	var failed error
	for _, p := range pairs {
		if len(req.Files) == 0 {
			break
		}
		resp, err := sync.AskDelete(ctx, p.Node, req, named.Bytes)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("delete on %s: %w", p.Node.Name, err))
			continue
		}
		printDeleteAnswer(out, p.Node.Name, resp, dryRun)
		for _, file := range resp.Left {
			left[file.Path] = true
		}
		if len(resp.Deleted) > 0 && !dryRun {
			failed = errors.Join(failed, syncPairs(cmd, cfg, s, []sync.Pair{p}, false, sync.Options{}))
		}
	}
	return errors.Join(failed, notAllDeleted(len(left)+len(named.Missed)))
}

func printDeleteAnswer(out io.Writer, node string, resp syncproto.DeleteResponse, dryRun bool) {
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	for _, path := range resp.Deleted {
		fmt.Fprintf(out, "%s on %s  %s\n", verb, node, sync.Printable(path))
	}
	for _, file := range resp.Left {
		fmt.Fprintf(out, "left  %s: on %s, %s\n", sync.Printable(file.Path), node, sync.Printable(file.Why))
	}
	if len(resp.Deleted) > 0 && !dryRun {
		fmt.Fprintf(out, "%s keeps them in the history of the folder, %s.\n", node, sync.HistoryDirName)
	}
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
