package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// newTombstoneCmd returns `squirrel tombstone <volume> [path...]`: without
// paths it lists the offloaded files without a proven copy, and with paths it
// records that the named ones are gone forever.
func newTombstoneCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tombstone <volume> [path...]",
		Short: "List offloaded files without a proven copy, and accept that they are gone forever",
		Long: `Without a path, list the offloaded files (removed here to free up space) without
a proven copy and those gone forever. With paths, put a tombstone on each named
one, or on every one below a named folder; "." names all. This also ends the
alarm of a destination or machine that lost nothing but such files. Nothing is
deleted.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTombstone(cmd, args[0], args[1:])
		},
	}
}

func runTombstone(cmd *cobra.Command, volumeName string, paths []string) error {
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	volume, err := s.GetVolumeByName(ctx, volumeName)
	if store.IsNotFound(err) {
		return fmt.Errorf("volume %q has no index rows, so no file of it was offloaded", volumeName)
	}
	if err != nil {
		return err
	}
	keyRefusal, err := status.KeyRefusal(ctx, s, keys.Path(cfg.Path))
	if err != nil {
		return err
	}
	unheld, err := offload.Unheld(ctx, s, offload.UnheldOptions{
		VolumeID: volume.ID, Destinations: cfg.Destinations,
		Machines: slices.Sorted(maps.Keys(cfg.Nodes)), KeyRefusal: keyRefusal,
	})
	if err != nil {
		return err
	}
	gone := slices.DeleteFunc(slices.Clone(unheld), func(f offload.UnheldFile) bool { return !tombstoned(f) })
	var open []store.FileRow
	for _, f := range slices.DeleteFunc(unheld, tombstoned) {
		open = append(open, f.FileRow)
	}
	if len(paths) > 0 {
		return placeTombstones(ctx, out, s, volume, open, paths)
	}
	return listUnheld(ctx, out, s, cfg, volume.Name, open, gone)
}

func listUnheld(ctx context.Context, out io.Writer, s *store.Store, cfg *config.Config, volume string, open []store.FileRow, gone []offload.UnheldFile) error {
	if len(open) > 0 {
		places, err := s.ContentPlaces(ctx, open)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, offloadedFiles(len(open), volume, "has no proven copy:", "have no proven copy:"))
		for _, f := range open {
			fmt.Fprintf(out, "  %s  %s  %s\n", sync.Printable(f.Path), humanBytes(f.SizeBytes), lastKnown(cfg, places[f.ContentID]))
		}
		fmt.Fprintf(out, "Before you give one up, look on unplugged disks, on your other machines and on disks that left the config. After a restore of the index, run `squirrel sync` and `squirrel verify` first: a file counts as safe again once a disk is checked, or once a sync to the machine that holds it ran. A disk that only left the config counts again once it is back there and `squirrel verify` ran. If you find a file, put it back into the folder and run `squirrel index %s`.\n", volume)
		fmt.Fprintf(out, "To accept that a file is gone forever, name it or its folder, such as `squirrel tombstone %s %s`. This deletes nothing.\n", volume, shellWord(open[0].Path))
	}
	if len(gone) > 0 {
		if len(open) > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintln(out, offloadedFiles(len(gone), volume, "is gone forever, which you accepted:", "are gone forever, which you accepted:"))
	}
	for _, f := range gone {
		day := time.Unix(0, f.TombstonedAtNs).Format(time.DateOnly)
		fmt.Fprintf(out, "  %s  %s  tombstone of %s\n", sync.Printable(f.Path), humanBytes(f.SizeBytes), day)
	}
	if len(open) == 0 && len(gone) == 0 {
		fmt.Fprintf(out, "No offloaded file of %s is without a proven copy.\n", volume)
	}
	return nil
}

// lastKnown words where the index has a record of a copy. places is true where
// the copy was found lost.
func lastKnown(cfg *config.Config, places map[string]bool) string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(places)) {
		where := "last known at " + name
		if places[name] {
			where = "lost at " + name
		}
		if cfg.Destinations[name] == nil && cfg.Nodes[name] == nil {
			where += " (not in the config)"
		}
		out = append(out, where)
	}
	return cmp.Or(strings.Join(out, ", "), "no destination has a record of it")
}

func placeTombstones(ctx context.Context, out io.Writer, s *store.Store, volume store.Volume, open []store.FileRow, paths []string) error {
	named, err := offload.Named(open, paths)
	if err != nil {
		return err
	}
	runID, err := s.PlaceTombstones(ctx, volume, named, ackOperator())
	if err != nil {
		return err
	}
	fmt.Fprintln(out, offloadedFiles(len(named), volume.Name, "has a tombstone now:", "have a tombstone now:"))
	for _, f := range named {
		fmt.Fprintf(out, "  %s  %s\n", sync.Printable(f.Path), humanBytes(f.SizeBytes))
	}
	places, err := s.ContentPlaces(ctx, named)
	if err != nil {
		return err
	}
	alarms, err := s.ListDestinationAlarms(ctx)
	for _, a := range alarms {
		if slices.ContainsFunc(named, func(f store.FileRow) bool { return places[f.ContentID][a.Destination] }) {
			switch _, err := s.AcknowledgeDestinationAlarm(ctx, a.Destination, ackOperator(), runID); {
			case err == nil:
				fmt.Fprintf(out, "%s is no longer in alarm: every file it lost has a tombstone.\n", a.Destination)
			case errors.Is(err, store.ErrAlarmStands):
				fmt.Fprintf(out, "%s is still in alarm, maybe for more than the files with a tombstone, such as older versions of deleted files. To end the alarm: `squirrel verify clear-alarm %[1]s`\n", a.Destination)
			case errors.Is(err, store.ErrUnreportedLoss):
				fmt.Fprintf(out, "%s is still in alarm. To end the alarm: `squirrel verify %[1]s`, then `squirrel verify clear-alarm %[1]s`\n", a.Destination)
			case !store.IsNotFound(err):
				return err
			}
		}
	}
	return err
}

func offloadedFiles(n int, volume, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("1 offloaded file of %s %s", volume, one)
	}
	return fmt.Sprintf("%d offloaded files of %s %s", n, volume, many)
}

// shellWord quotes a path where a shell would read it as more than one word.
func shellWord(path string) string {
	if !strings.ContainsAny(path, " \t\n'\"\\$`&|;<>()*?[]{}#~!") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
