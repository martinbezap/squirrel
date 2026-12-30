package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/volmark"
)

// guardFreedFiles reports whether to go on installing the index at next in
// place of the one at live. It fails when live records offloaded files that next
// would lose track of and that aren't on disk; --force names them and asks
// instead. It also asks about those on disk that restoring from next would put
// another version in place of.
func guardFreedFiles(cmd *cobra.Command, cfg *config.Config, plan wholeComputerPlan, opts wholeComputerOptions, live, next string) (bool, error) {
	out := cmd.OutOrStdout()
	freed, err := store.ForgottenFreedFiles(cmd.Context(), live, next, plan.volumes, plan.dest.Name)
	gone, atRisk, replaces := sortFreed(freed)
	switch {
	case err != nil && opts.Force:
		fmt.Fprintf(out, "the offloaded files of %s could not be checked: %v\n", live, err)
		return true, nil
	case err != nil:
		return false, fmt.Errorf("could not check which offloaded files %s records, and --force replaces it without the check: %w", live, err)
	case len(gone) > 0 && !opts.Force:
		list, commands := describeForgotten(cfg, opts.From, gone)
		return false, fmt.Errorf("%sBring them back first, then run the whole-computer restore again:\n%s"+
			"A restore replaces a file edited since the last index, and keeps the edited one under %s/.\n"+
			"For files that can't be restored or don't fit on this disk, --force replaces the index all the same",
			list, commands, sync.RestoreHistoryDirName)
	case len(atRisk) == 0:
		return true, nil
	}
	list, _ := describeForgotten(cfg, opts.From, atRisk)
	if replaces {
		list += "Where the new index has another version, this restore puts that version in place, " +
			"and the one on disk moves to " + sync.RestoreHistoryDirName + "/.\n"
	}
	fmt.Fprintf(out, "%sThe replaced index is kept beside the new one.\n", list)
	return confirmPhase(cmd, opts, "replace the index with one that forgets these files?"), nil
}

// guardRestore refuses to put the index at next in place of the one at live when
// that forgets offloaded files that aren't on disk, or when that can't be
// checked. force goes on and says what is lost.
func guardRestore(cmd *cobra.Command, cfg *config.Config, live, next string, force bool) error {
	out := cmd.OutOrStdout()
	freed, err := store.ForgottenFreedFiles(cmd.Context(), live, next, []string{}, "")
	gone, _, _ := sortFreed(freed)
	switch {
	case err != nil && force:
		fmt.Fprintf(out, "the offloaded files of %s could not be checked: %v\n", live, err)
	case err != nil:
		return fmt.Errorf("could not check which offloaded files %s records, and --force replaces it without the check: %w", live, err)
	case len(gone) == 0:
	case force:
		list, _ := describeForgotten(cfg, "", gone)
		fmt.Fprint(out, list)
	default:
		list, commands := describeForgotten(cfg, "", gone)
		return fmt.Errorf("%sBring them back first, then run db restore again:\n%s"+
			"For files that can't be restored or don't fit on this disk, --force replaces the index all the same", list, commands)
	}
	return nil
}

// sortFreed picks the files at risk: gone aren't on disk, atRisk adds those this
// restore puts another version in place of, and replaces says if there are any.
func sortFreed(freed []store.FreedFile) (gone, atRisk []store.FileWithVolume, replaces bool) {
	for _, f := range freed {
		back := backOnDisk(f.FileWithVolume)
		if !back {
			gone = append(gone, f.FileWithVolume)
		}
		if !back || f.Replaced {
			atRisk = append(atRisk, f.FileWithVolume)
			replaces = replaces || f.Replaced
		}
	}
	return gone, atRisk, replaces
}

// backOnDisk reports whether the freed file is at its path again: as the index
// recorded it, or else with its content.
func backOnDisk(f store.FileWithVolume) bool {
	return offload.OnDisk(f) || sync.HoldsContent(filepath.Join(f.Volume.Path, f.File.Path), f.File.SizeBytes, f.File.Blake3)
}

// describeForgotten lists the files by volume, and writes the commands that
// bring each volume's files back.
func describeForgotten(cfg *config.Config, from string, files []store.FileWithVolume) (list, commands string) {
	var l, c strings.Builder
	fmt.Fprintf(&l, "the new index would forget %d file(s) that the current one records as offloaded:\n", len(files))
	for len(files) > 0 {
		volume := files[0].Volume
		n := slices.IndexFunc(files, func(f store.FileWithVolume) bool { return f.Volume.Name != volume.Name })
		if n < 0 {
			n = len(files)
		}
		fmt.Fprintf(&l, "  volume %s: %d file(s)\n", volume.Name, n)
		for _, f := range files[:min(n, offloadedPathsShown)] {
			fmt.Fprintf(&l, "    %s\n", f.File.Path)
		}
		if more := n - offloadedPathsShown; more > 0 {
			fmt.Fprintf(&l, "    … and %d more\n", more)
		}
		switch source := restoreSource(cfg, volume.Name, from); {
		case source != "":
			if volmark.Validate(volume.Path, volume.Name) != nil {
				fmt.Fprintf(&c, "  %s is not in place: mount its disk or put the folder back first.\n", volume.Path)
			}
			if _, machine := cfg.Nodes[source]; !machine {
				writeRestoreConfig(&c, cfg, source, volume)
			}
			fmt.Fprintf(&c, "  squirrel restore %s --from %s --in-place\n", volume.Name, source)
		case cfg == nil || cfg.Volumes[volume.Name] == nil:
			fmt.Fprintf(&c, "  squirrel restore %s --from <destination> --in-place, with a config that declares the volume\n", volume.Name)
		default:
			fmt.Fprintf(&c, "  volume %s syncs to nothing `restore` can read — see the disaster runbooks.\n", volume.Name)
		}
		files = files[n:]
	}
	return l.String(), c.String()
}

// restoreSource is what to restore a volume's offloaded files from: a
// destination that offload required to hold them, else one the volume syncs to,
// else such a machine. A volume the config lacks gets from, as does every volume
// without a config, and one with neither gets "".
func restoreSource(cfg *config.Config, volume, from string) string {
	if cfg == nil || cfg.Volumes[volume] == nil {
		return from
	}
	vol := cfg.Volumes[volume]
	names := slices.Concat(vol.OffloadRequires, vol.SyncTo)
	for _, name := range names {
		if dest, ok := cfg.Destinations[name]; ok && dest.Type != "kopia" {
			return name
		}
	}
	for _, name := range names {
		if _, ok := cfg.Nodes[name]; ok {
			return name
		}
	}
	return ""
}
