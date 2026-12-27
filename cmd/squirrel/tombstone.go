package main

import (
	"context"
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

// newTombstoneCmd returns `squirrel tombstone <volume> [path...]`: it lists the
// offloaded files without a proven copy, and with --yes records that the ones
// without any copy are gone forever.
func newTombstoneCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "tombstone <volume> [path...]",
		Short: "List offloaded files without a proven copy, and accept that lost ones are gone forever",
		Long: `List the offloaded files of a volume that nothing is proven to hold, and say of
each where a copy was lost or may still be. Without --yes nothing changes.

With --yes each file with no copy that squirrel knows of gets a tombstone: the
record that it is gone forever, which lets status turn green again. The file
stays in the index, and nothing is deleted. A file that may still have a copy
gets one only when you name it or its folder. A file that is safe never gets one.

A tombstone ends the alarm of a place that is about nothing but tombstoned files.
It stops counting when a check proves a copy again, when a copy is recorded lost
again, or when the file is put back and offloaded again.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTombstone(cmd, args[0], args[1:], yes)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "place the tombstones: on every file with no copy left, or also on the files at the given paths that may still have one")
	return cmd
}

func runTombstone(cmd *cobra.Command, volumeName string, paths []string, yes bool) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	volume, err := s.GetVolumeByName(cmd.Context(), volumeName)
	if store.IsNotFound(err) {
		return fmt.Errorf("volume %q has no index rows, so no file of it was offloaded", volumeName)
	}
	if err != nil {
		return err
	}
	keyRefusal, err := status.KeyRefusal(cmd.Context(), s, keys.Path(cfg.Path))
	if err != nil {
		return err
	}
	survey, err := offload.SurveyTombstones(cmd.Context(), s, volume, paths, offload.UnheldOptions{
		Destinations: cfg.Destinations,
		Machines:     slices.Sorted(maps.Keys(cfg.Nodes)),
		KeyRefusal:   keyRefusal,
	})
	if err != nil {
		return err
	}
	l := lostList{out: cmd.OutOrStdout(), cfg: cfg, volume: volume, survey: survey}
	if yes {
		return placeTombstones(cmd.Context(), s, l, len(paths) > 0)
	}
	return l.print(cmd.Context(), s)
}

// lostList writes what a survey of a volume's offloaded files found.
type lostList struct {
	out    io.Writer
	cfg    *config.Config
	volume store.Volume
	survey offload.Survey
}

func (l lostList) print(ctx context.Context, s *store.Store) error {
	var noCopy, unclear, gone []offload.Traced
	for _, t := range l.survey.Unheld {
		switch {
		case t.Gone():
			gone = append(gone, t)
		case t.Unclear():
			unclear = append(unclear, t)
		default:
			noCopy = append(noCopy, t)
		}
	}
	for _, path := range l.survey.Safe {
		fmt.Fprintf(l.out, "%s: a copy of it is safe by the last check\n", sync.Printable(path))
	}
	if len(noCopy)+len(unclear)+len(gone)+len(l.survey.Past) == 0 {
		fmt.Fprintf(l.out, "No offloaded file of %s is lost or without a proven copy.\n", l.volume.Name)
		return nil
	}
	offloaded := offloadDates{ctx: ctx, s: s, byRun: map[int64]string{}}
	if err := l.printNoCopy(noCopy, offloaded); err != nil {
		return err
	}
	if err := l.printUnclear(unclear, offloaded); err != nil {
		return err
	}
	l.printTombstoned(gone)
	return nil
}

func (l lostList) printNoCopy(files []offload.Traced, offloaded offloadDates) error {
	if len(files) == 0 {
		return nil
	}
	have, they := "have", "they are"
	if len(files) == 1 {
		have, they = "has", "it is"
	}
	fmt.Fprintf(l.out, "%s of %s %s no copy that Squirrel knows of:\n", offloadedCount(len(files)), l.volume.Name, have)
	for _, t := range files {
		where := "no record of a copy is left"
		if len(t.LostAt) > 0 {
			where = "lost at " + strings.Join(t.LostAt, ", ")
		}
		if err := l.printFile(t, offloaded, where); err != nil {
			return err
		}
	}
	fmt.Fprintf(l.out, "If you have a copy, put it back into the folder and run `squirrel index %s`. This machine knows only the places in its own config, so look on your other machines first.\n", l.volume.Name)
	fmt.Fprintf(l.out, "To accept that %s gone forever: `squirrel tombstone %s --yes`. It deletes nothing.\n", they, l.volume.Name)
	return nil
}

func (l lostList) printUnclear(files []offload.Traced, offloaded offloadDates) error {
	if len(files) == 0 {
		return nil
	}
	have, them := "have", "these files"
	if len(files) == 1 {
		have, them = "has", "this file"
	}
	fmt.Fprintf(l.out, "\n%s of %s %s no proven copy, but may still have one:\n", offloadedCount(len(files)), l.volume.Name, have)
	for _, t := range files {
		if err := l.printFile(t, offloaded, "maybe at "+strings.Join(l.maybePlaces(t), ", ")); err != nil {
			return err
		}
	}
	fmt.Fprintln(l.out, "Connect the place, put it back into the config if it is missing there, and run `squirrel verify <place>`.")
	fmt.Fprintf(l.out, "`--yes` leaves %s out. If you know that one is gone, name it: `squirrel tombstone %s %s --yes`\n",
		them, l.volume.Name, shellWord(files[0].Path))
	return nil
}

func (l lostList) printFile(t offload.Traced, offloaded offloadDates, where string) error {
	date, err := offloaded.of(t.StatusChangedRunID.Int64)
	if err != nil {
		return err
	}
	fmt.Fprintf(l.out, "  %s  %s  offloaded %s, %s\n", sync.Printable(t.Path), humanBytes(t.SizeBytes), date, where)
	return nil
}

// maybePlaces words every place that may still have the file.
func (l lostList) maybePlaces(t offload.Traced) []string {
	var out []string
	for _, p := range t.MaybeAt {
		destination, machine := l.cfg.Destinations[p.Name], l.cfg.Nodes[p.Name]
		switch {
		case p.ReportedBy != "":
			out = append(out, fmt.Sprintf("%s (as %s reported)", p.Name, p.ReportedBy))
		case destination == nil && machine == nil:
			out = append(out, p.Name+" (not in the config)")
		case destination != nil && !destination.Verifiable():
			out = append(out, p.Name+" (a kopia repository, look in its snapshots)")
		default:
			out = append(out, p.Name)
		}
	}
	for _, folder := range t.AwayIn {
		out = append(out, "the folder of volume "+folder)
	}
	if t.InFolder {
		out = append(out, fmt.Sprintf("this folder, where a file is at its path (run `squirrel index %s`)", l.volume.Name))
	}
	return out
}

func (l lostList) printTombstoned(gone []offload.Traced) {
	if len(gone) > 0 {
		are := "are"
		if len(gone) == 1 {
			are = "is"
		}
		fmt.Fprintf(l.out, "\n%s of %s %s gone forever:\n", offloadedCount(len(gone)), l.volume.Name, are)
		for _, t := range gone {
			l.printTombstone(t.Path, t.SizeBytes, t.TombstonedAtNs)
		}
	}
	past := l.survey.Past
	switch {
	case len(past) == 1:
		fmt.Fprintln(l.out, "1 earlier tombstone no longer counts, because the file came back or changed:")
	case len(past) > 1:
		fmt.Fprintf(l.out, "%d earlier tombstones no longer count, because the files came back or changed:\n", len(past))
	}
	for _, t := range past {
		l.printTombstone(t.Path, t.SizeBytes, t.PlacedAtNs)
	}
}

func (l lostList) printTombstone(path string, size, placedAtNs int64) {
	fmt.Fprintf(l.out, "  %s  %s  tombstone of %s\n", sync.Printable(path), humanBytes(size), day(placedAtNs))
}

// offloadDates reads on which day each offload run ran.
type offloadDates struct {
	ctx   context.Context
	s     *store.Store
	byRun map[int64]string
}

func (d offloadDates) of(runID int64) (string, error) {
	if date, ok := d.byRun[runID]; ok {
		return date, nil
	}
	run, err := d.s.GetRun(d.ctx, runID)
	if err != nil {
		return "", fmt.Errorf("look up offload run %d: %w", runID, err)
	}
	d.byRun[runID] = day(run.StartedAtNs)
	return d.byRun[runID], nil
}

func day(atNs int64) string { return time.Unix(0, atNs).Format(time.DateOnly) }

func offloadedCount(n int) string {
	if n == 1 {
		return "1 offloaded file"
	}
	return fmt.Sprintf("%d offloaded files", n)
}

// shellWord quotes a path where a shell would read it as more than one word.
func shellWord(path string) string {
	if !strings.ContainsAny(path, " \t\n'\"\\$`&|;<>()*?[]{}#~!") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
