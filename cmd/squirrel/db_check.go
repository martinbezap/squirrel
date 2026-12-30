package main

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/store"
)

func newDBCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Check the index database and its folder hashes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDBCheck(cmd)
		},
	}
}

func runDBCheck(cmd *cobra.Command) error {
	cfg, err := tryLoadConfig(cmd)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	out := cmd.OutOrStdout()
	if err := checkDatabase(cmd.Context(), s, out); err != nil {
		return err
	}
	if err := checkFolderHashes(cmd.Context(), s, out); err != nil {
		return err
	}
	fmt.Fprintln(out, "ok")
	return nil
}

func checkDatabase(ctx context.Context, s *store.Store, out io.Writer) error {
	rows, err := s.IntegrityCheck(ctx)
	if err != nil {
		return err
	}
	if store.IsIntegrityClean(rows) {
		return nil
	}
	for _, line := range rows {
		fmt.Fprintln(out, line)
	}
	return fmt.Errorf("integrity_check reported %d issue(s); restore from a backup or run SQLite's RECOVER", len(rows))
}

// checkFolderHashes derives the hashes of every folder again from the index
// rows below it and prints each folder whose stored hash differs.
func checkFolderHashes(ctx context.Context, s *store.Store, out io.Writer) error {
	volumes, err := s.ListVolumes(ctx)
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	total := 0
	for _, v := range volumes {
		diverged, err := s.CheckFolderHashes(ctx, v.ID)
		if err != nil {
			return fmt.Errorf("check folder hashes of %q: %w", v.Name, err)
		}
		printDivergedFolders(out, v.Name, diverged)
		total += len(diverged)
	}
	if total > 0 {
		return fmt.Errorf("%d folder hash(es) don't match the files below them; restore from a backup", total)
	}
	return nil
}

func printDivergedFolders(out io.Writer, volume string, diverged []store.FolderHashDivergence) {
	for _, d := range diverged {
		path := d.Path
		if path == "" {
			path = "(root)"
		}
		if d.ShallowDiverged {
			fmt.Fprintf(out, "%s: %s shallow: stored=%x derived=%x\n", volume, path, d.StoredShallow, d.DerivedShallow)
		}
		if d.DeepDiverged {
			fmt.Fprintf(out, "%s: %s deep: stored=%x derived=%x\n", volume, path, d.StoredDeep, d.DerivedDeep)
		}
	}
}
