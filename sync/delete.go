package sync

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
)

// DeleteResult is what Delete did, or with a dry run would do.
type DeleteResult struct {
	// Syncs report what the syncs did besides deleting the named files.
	Syncs []Report
	// Deleted names the files which are deleted, and On the machines which
	// deleted them.
	Deleted []string
	On      []string
	// Left are the named files which are still here, and why.
	Left []FailedFile
	// Missed are the paths which name no file of the index.
	Missed []string
}

// Delete deletes files of one folder from a machine which syncs it to the
// machines of pairs: a sync sends the deletions, and a second one removes the
// files here.
func Delete(ctx context.Context, s *store.Store, pairs []Pair, paths []string, opts Options) (DeleteResult, error) {
	var res DeleteResult
	selectors, err := pathselect.Clean(paths)
	if err != nil {
		return res, err
	}
	volume, err := s.GetVolumeByName(ctx, pairs[0].Volume.Name)
	if err != nil {
		return res, err
	}
	vol := pairs[0].Volume
	rows, missed, err := deletions.Named(ctx, s, volume.ID, selectors, func(path string) bool {
		return isReservedFolderPath(path) || vol.Ignored.Has(path)
	})
	res.Missed = missed
	if err != nil || len(rows) == 0 {
		return res, err
	}
	for _, row := range rows {
		opts.Delete = append(opts.Delete, store.AgreedFile{Path: row.Path, Blake3: row.Blake3})
	}
	named := opts.deletes
	reached, err := res.syncTo(ctx, s, pairs, opts)
	if len(reached) == 0 && !res.anySent(named) {
		return res, err
	}
	if !opts.DryRun && res.anySent(named) {
		opts.Delete = nil
		_, again := res.syncTo(ctx, s, reached, opts)
		err = errors.Join(err, again)
	}
	err = errors.Join(err, res.sortOut(ctx, s, volume.ID, rows, opts.DryRun))
	res.leaveOutOfSyncs(named)
	return res, err
}

// deletes reports whether a person wants the file at rel deleted.
func (o Options) deletes(rel string) bool {
	_, found := slices.BinarySearchFunc(o.Delete, rel, func(f store.AgreedFile, rel string) int { return cmp.Compare(f.Path, rel) })
	return found
}

// syncTo syncs to each machine, and returns those which it reached.
func (r *DeleteResult) syncTo(ctx context.Context, s *store.Store, pairs []Pair, opts Options) (reached []Pair, err error) {
	for _, p := range pairs {
		rep, failed := RunPair(ctx, s, p, opts)
		r.Syncs = append(r.Syncs, rep)
		if failed != nil {
			err = errors.Join(err, fmt.Errorf("sync to %s: %w", p.TargetName(), failed))
			continue
		}
		reached = append(reached, p)
	}
	return reached, err
}

func (r *DeleteResult) anySent(named func(string) bool) bool {
	return slices.ContainsFunc(r.Syncs, func(rep Report) bool { return slices.ContainsFunc(rep.Deletions.Sent, named) })
}

// sortOut says for each named file whether it is deleted, or why it is left.
func (r *DeleteResult) sortOut(ctx context.Context, s *store.Store, volumeID int64, rows []store.FileRow, dryRun bool) error {
	sent, staying, unsent := map[string]string{}, map[string]string{}, map[string]string{}
	for _, rep := range r.Syncs {
		for _, p := range rep.Deletions.Sent {
			sent[p] = rep.Destination
		}
		for _, p := range rep.Deletions.Kept {
			unsent[p] = rep.Destination + " has another version of it, or can't keep it"
		}
		for _, f := range rep.Deletions.Unsent {
			unsent[f.Object] = cmp.Or(unsent[f.Object], f.Message)
		}
		for _, f := range rep.Deletions.Staying {
			staying[f.Object] = f.Message
		}
	}
	for _, row := range rows {
		_, err := s.GetByPath(ctx, volumeID, row.Path)
		on := sent[row.Path]
		if on != "" && !slices.Contains(r.On, on) {
			r.On = append(r.On, on)
		}
		switch {
		case store.IsNotFound(err) || err == nil && dryRun && on != "":
			r.Deleted = append(r.Deleted, row.Path)
		case err != nil:
			return err
		case on != "":
			why := "it is deleted on " + on + " and still here: " + cmp.Or(staying[row.Path], "the next sync removes it")
			r.Left = append(r.Left, FailedFile{Object: row.Path, Message: why})
		default:
			r.Left = append(r.Left, FailedFile{Object: row.Path, Message: cmp.Or(unsent[row.Path], "no sync sent its deletion")})
		}
	}
	return nil
}

// leaveOutOfSyncs takes the named files out of the reports of the syncs, as the
// result speaks of them.
func (r *DeleteResult) leaveOutOfSyncs(named func(string) bool) {
	for i := range r.Syncs {
		d := &r.Syncs[i].Deletions
		d.Sent = slices.DeleteFunc(d.Sent, named)
		d.Kept = slices.DeleteFunc(d.Kept, named)
		d.Outdated = slices.DeleteFunc(d.Outdated, named)
		d.Staying = slices.DeleteFunc(d.Staying, func(f FailedFile) bool { return named(f.Object) })
		r.Syncs[i].Fetch.Removed = slices.DeleteFunc(r.Syncs[i].Fetch.Removed, named)
	}
}

// collectNamed adds the files which a person wants deleted to those the sync
// sends, and notes why it can't send one. Their agreements stay as they are, so
// that the next fetch finds each deleted and unchanged.
func (d *nodeSyncDriver) collectNamed() ([]store.AgreedFile, error) {
	var named []store.AgreedFile
	for _, file := range d.opts.Delete {
		send, why, err := d.judgeNamed(file)
		if err != nil {
			return nil, err
		}
		if why != "" {
			d.report.Deletions.Unsent = append(d.report.Deletions.Unsent, FailedFile{Object: file.Path, Message: why})
		}
		if _, sent := d.deleting[file.Path]; send && !sent {
			d.deleting[file.Path] = file.Blake3
			named = append(named, file)
		}
	}
	return named, nil
}

// judgeNamed says whether the deletion of a named file can go to the machine. A
// file which this sync has removed already needs neither.
func (d *nodeSyncDriver) judgeNamed(file store.AgreedFile) (send bool, why string, err error) {
	row, err := d.store.GetByPath(d.ctx, d.volID, file.Path)
	if store.IsNotFound(err) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	agreed, err := d.agreedOn(file.Path)
	if err != nil {
		return false, "", err
	}
	index := "run `squirrel index " + d.vol.Name + "` and try again"
	switch {
	case row.Status == store.StatusOffloaded:
		why = "it is offloaded here: run `squirrel delete` on " + d.node.Name
	case agreed.Blake3 == nil || agreed.Deleted:
		why = "it had never been synced with " + d.node.Name
	case !bytes.Equal(agreed.Blake3, row.Blake3) || !bytes.Equal(file.Blake3, row.Blake3):
		why = "it had changed since the last sync with " + d.node.Name
	case row.Status == store.StatusPresent && !HoldsContent(d.localPath(file.Path), row.SizeBytes, row.Blake3):
		why = "the file here is not the listed one any more: " + index
	case row.Status == store.StatusMissing && d.standsAt(file.Path):
		why = "something is at its path again: " + index
	}
	return why == "", why, nil
}
