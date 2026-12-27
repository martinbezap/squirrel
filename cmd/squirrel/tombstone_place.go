package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// chosenTombstones is what `tombstone --yes` does with the surveyed files.
type chosenTombstones struct {
	files []offload.Traced
	// lostAt are the places that lost a copy of a chosen or tombstoned file.
	lostAt []string
	// unclear and inFolder count the files left out.
	unclear, inFolder int
}

// chooseTombstones picks every file with no copy left, and with named paths also
// those which may still have one.
func chooseTombstones(unheld []offload.Traced, named bool) chosenTombstones {
	var c chosenTombstones
	for _, t := range unheld {
		switch {
		case t.Gone():
		case t.InFolder:
			c.inFolder++
			continue
		case t.Unclear() && !named:
			c.unclear++
			continue
		default:
			c.files = append(c.files, t)
		}
		c.lostAt = append(c.lostAt, t.LostAt...)
	}
	slices.Sort(c.lostAt)
	c.lostAt = slices.Compact(c.lostAt)
	return c
}

func placeTombstones(ctx context.Context, s *store.Store, l lostList, named bool) error {
	if named && len(l.survey.Safe) > 0 {
		return fmt.Errorf("%s got no tombstone, and nothing was changed: by the last check, a copy of it is safe", sync.Printable(l.survey.Safe[0]))
	}
	chosen := chooseTombstones(l.survey.Unheld, named)
	requests := make([]store.TombstoneRequest, len(chosen.files))
	sizes := map[string]int64{}
	for i, t := range chosen.files {
		requests[i] = store.TombstoneRequest{Path: t.Path, ContentID: t.ContentID, FreedRunID: t.StatusChangedRunID.Int64}
		sizes[t.Path] = t.SizeBytes
	}
	placed, alarms, err := s.PlaceTombstones(ctx, l.volume, requests, chosen.lostAt, ackOperator())
	if err != nil {
		return err
	}
	switch len(placed) {
	case 0:
		fmt.Fprintf(l.out, "No file of %s got a tombstone.\n", l.volume.Name)
	case 1:
		fmt.Fprintf(l.out, "1 offloaded file of %s has a tombstone now:\n", l.volume.Name)
	default:
		fmt.Fprintf(l.out, "%d offloaded files of %s have a tombstone now:\n", len(placed), l.volume.Name)
	}
	for _, f := range placed {
		fmt.Fprintf(l.out, "  %s  %s\n", sync.Printable(f.Path), humanBytes(sizes[f.Path]))
	}
	l.printLeftOut(chosen)
	for _, a := range alarms {
		if err := l.printAlarmEnding(ctx, s, a); err != nil {
			return err
		}
	}
	return nil
}

func (l lostList) printLeftOut(c chosenTombstones) {
	if c.unclear > 0 {
		fmt.Fprintf(l.out, "Left out, because a copy may still be there: %s. `squirrel tombstone %s` lists where.\n", offloadedCount(c.unclear), l.volume.Name)
	}
	if c.inFolder > 0 {
		fmt.Fprintf(l.out, "Left out, because a file is at its path in the folder: %s. Run `squirrel index %s`.\n", offloadedCount(c.inFolder), l.volume.Name)
	}
}

func (l lostList) printAlarmEnding(ctx context.Context, s *store.Store, a store.AlarmEnding) error {
	name := a.Destination
	if !a.Ended {
		if a.OtherFiles {
			fmt.Fprintf(l.out, "%s stays in alarm: it also lost copies of files without a tombstone. `squirrel verify ack %s` ends the alarm for copies that you don't need there.\n", name, name)
		} else {
			fmt.Fprintf(l.out, "%s stays in alarm: the alarm is about more than these tombstones cover. `squirrel verify %s` says what stands.\n", name, name)
		}
		return nil
	}
	if l.cfg.Destinations[name] != nil {
		lost, err := s.DestinationLostEverything(ctx, name)
		if err != nil {
			return err
		}
		if lost {
			fmt.Fprintf(l.out, "%s is no longer in alarm, but it has no copy left. Run `squirrel destination reset %s --dry-run` to start it over.\n", name, name)
			return nil
		}
	}
	history, err := s.VerifyHistory(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(l.out, "%s is no longer in alarm.", name)
	if _, failed := history.Standing[name]; failed && (l.cfg.Destinations[name] != nil || l.cfg.Nodes[name] != nil) {
		fmt.Fprintf(l.out, " Its line in `squirrel status` stays amber until the next check: run `squirrel verify %s`, or leave it to the agent.", name)
	}
	fmt.Fprintln(l.out)
	return nil
}
