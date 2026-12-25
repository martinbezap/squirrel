package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// errInstallDeclined ends phase 1 when the operator keeps the live index.
var errInstallDeclined = errors.New("install declined")

// guardFreedFiles stops the install of the index at next when the one at live
// records offloaded files that next would lose track of. --force goes on after
// naming them and asking.
func guardFreedFiles(cmd *cobra.Command, cfg *config.Config, plan recoverPlan, opts recoverOptions, live, next string) error {
	out := cmd.OutOrStdout()
	files, err := store.ForgottenFreedFiles(cmd.Context(), live, next, plan.volumes, plan.dest.Name)
	switch {
	case err != nil && opts.Force:
		fmt.Fprintf(out, "the offloaded files of %s could not be checked: %v\n", live, err)
		return nil
	case err != nil:
		return fmt.Errorf("could not check which offloaded files %s records, and --force replaces it without the check: %w", live, err)
	case len(files) == 0:
		return nil
	}
	list, commands := describeForgotten(cfg, opts.From, files)
	if !opts.Force {
		return fmt.Errorf("%sBring them back first, then run recover again:\n%s"+
			"For files that can't be restored or don't fit on this disk, --force replaces the index all the same", list, commands)
	}
	fmt.Fprintf(out, "%sThe replaced index is kept beside the new one.\n", list)
	if !confirmPhase(cmd, opts, "replace the index with one that forgets these files?") {
		return errInstallDeclined
	}
	return nil
}

// describeForgotten lists the files by volume, and writes the commands that
// bring each volume's files back.
func describeForgotten(cfg *config.Config, from string, files []store.FreedFile) (list, commands string) {
	var l, c strings.Builder
	fmt.Fprintf(&l, "the new index would forget %d file(s) that the current one records as offloaded:\n", len(files))
	for len(files) > 0 {
		volume := store.Volume{Name: files[0].Volume, Path: files[0].VolumePath}
		n := slices.IndexFunc(files, func(f store.FreedFile) bool { return f.Volume != volume.Name })
		if n < 0 {
			n = len(files)
		}
		fmt.Fprintf(&l, "  volume %s: %d file(s)\n", volume.Name, n)
		for _, f := range files[:min(n, offloadedPathsShown)] {
			fmt.Fprintf(&l, "    %s\n", f.Path)
		}
		if more := n - offloadedPathsShown; more > 0 {
			fmt.Fprintf(&l, "    … and %d more\n", more)
		}
		if source := restoreSource(cfg, volume.Name, from); source != "" {
			writeRestore(&c, cfg, source, volume)
		} else {
			fmt.Fprintf(&c, "  volume %s syncs to nothing `restore` can read: the recovery guide says how to push it back from another machine.\n", volume.Name)
		}
		files = files[n:]
	}
	return l.String(), c.String()
}

// restoreSource is the destination to restore a volume's offloaded files from:
// one that offload required to hold them, else one the volume syncs to. A volume
// the config lacks gets from, and one with no readable destination gets "".
func restoreSource(cfg *config.Config, volume, from string) string {
	vol, ok := cfg.Volumes[volume]
	if !ok {
		return from
	}
	for _, name := range slices.Concat(vol.OffloadRequires, vol.SyncTo) {
		if dest, ok := cfg.Destinations[name]; ok && dest.Type != "kopia" {
			return name
		}
	}
	return ""
}
