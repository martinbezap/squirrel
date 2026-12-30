package sync

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// NodeConflict is one file of which this machine and the receiver each have a
// version the other never had.
type NodeConflict struct {
	Path string
	// KeptAs is the name under which the receiver keeps this machine's version.
	KeptAs string
	// Renamed is set once this machine's file has that name here too, so that the
	// receiver's version can come to Path. Until then Why says what keeps the file
	// at Path.
	Renamed bool
	Why     string
	// Archived is set where Path is archived: the receiver's version comes back to
	// it in the same sync.
	Archived bool
}

func (d *nodeSyncDriver) peer() store.Peer {
	return store.Peer{NodeID: d.peerNodeID, VolumeID: d.volID}
}

func (d *nodeSyncDriver) agreedOn(rel string) (store.Agreement, error) {
	if d.agreesOnNothing {
		return store.Agreement{}, nil
	}
	return d.store.GetAgreed(d.ctx, d.peer(), rel)
}

// takeAnswers reads the receiver's plan into the report. It records as agreed
// what both machines have now, and the old copies, whose later version the next
// fetch then brings, or whose deletion it carries out.
func (d *nodeSyncDriver) takeAnswers(plan syncproto.PlanResponse) error {
	var agreed []string
	staying := d.report.Deletions.staying()
	for _, f := range d.report.Fetch.Failed {
		staying[f.Object] = true
	}
	for _, a := range plan.Dispositions {
		content, sent := d.planned[a.Path]
		switch {
		case !sent:
		case a.Disposition == syncproto.DispositionIgnored:
			d.report.NodeIgnored = append(d.report.NodeIgnored, a.Path)
			continue
		case a.Disposition == syncproto.DispositionConflict:
			if err := d.keepAs(a, content); err != nil {
				return err
			}
			d.report.NodeConflicts = append(d.report.NodeConflicts, NodeConflict{Path: a.Path, KeptAs: a.KeptAs, Archived: d.mode.Archived(a.Path)})
			continue
		case a.Disposition == syncproto.DispositionBehind:
			d.report.NodeBehind = append(d.report.NodeBehind, a.Path)
		case a.Disposition == syncproto.DispositionDeleted:
			if !staying[a.Path] {
				d.report.Deletions.Outdated = append(d.report.Deletions.Outdated, a.Path)
			}
		case a.Disposition != syncproto.DispositionAlreadyCorrect && a.Disposition != syncproto.DispositionCopyFromExisting:
			continue
		}
		agreed = append(agreed, a.Path)
	}
	d.recordAlreadyCorrect(plan)
	if err := d.recordDeletions(plan.Deletions); err != nil {
		return err
	}
	return d.agree(agreed)
}

// agree records what the two machines now both have at each of the paths. The
// new names of conflicting files are recorded as the files get them here.
func (d *nodeSyncDriver) agree(paths []string) error {
	if d.opts.DryRun {
		return nil
	}
	var agreed []store.AgreedFile
	for _, rel := range paths {
		content, sent := d.planned[rel]
		if !sent || content.source != "" {
			continue
		}
		f, err := agreedFile(rel, content)
		if err != nil {
			return err
		}
		agreed = append(agreed, f)
	}
	return d.store.Agree(d.ctx, d.peer(), agreed)
}

// keepAs plans the upload of a conflicting file under the name the receiver gave
// it, which has to be a new one in the same folder.
func (d *nodeSyncDriver) keepAs(a syncproto.PlanDisposition, content plannedContent) error {
	if !restorablePath(a.KeptAs) || path.Dir(a.KeptAs) != path.Dir(a.Path) || a.KeptAs == a.Path {
		return fmt.Errorf("%s keeps %q as %q, which is no other name in its folder", d.node.Name, a.Path, a.KeptAs)
	}
	if _, sent := d.planned[a.KeptAs]; !sent {
		content.source = a.Path
		d.planned[a.KeptAs] = content
	}
	return nil
}

func agreedFile(rel string, content plannedContent) (store.AgreedFile, error) {
	digest, err := hex.DecodeString(content.hashHex)
	return store.AgreedFile{Path: rel, Blake3: digest}, err
}

func (d *nodeSyncDriver) failedPaths() map[string]bool {
	failed := map[string]bool{}
	for _, rel := range failingPaths(d.report.NodeVerify) {
		failed[rel] = true
	}
	return failed
}

// renameConflicts gives this machine's version of each conflicting file the name
// under which the receiver has it now. A file that can't be renamed stays, and
// the next sync gets the same answer.
func (d *nodeSyncDriver) renameConflicts() {
	if d.opts.DryRun {
		return
	}
	failed := d.failedPaths()
	for i := range d.report.NodeConflicts {
		c := &d.report.NodeConflicts[i]
		err := errors.New("its upload failed")
		if !failed[c.KeptAs] {
			err = d.renameConflict(*c)
		}
		c.Renamed = err == nil
		if err != nil {
			c.Why = err.Error()
		}
	}
	if err := d.store.FillUnknownFolderHashes(d.ctx, d.volID, d.report.RunID); err != nil {
		d.report.Warnings = append(d.report.Warnings, "hash the folders again: "+err.Error())
	}
}

// takeRestored reports the originals which arrived, and takes back what the fetch
// said about their paths before the receiver had them.
func (d *nodeSyncDriver) takeRestored(plan syncproto.PlanResponse) {
	failed, restored := d.failedPaths(), map[string]bool{}
	for _, a := range plan.Dispositions {
		if a.Disposition == syncproto.DispositionSupersede && a.KeptAs != "" && !failed[a.Path] {
			d.report.NodeRestored = append(d.report.NodeRestored, NodeConflict{Path: a.Path, KeptAs: a.KeptAs})
			restored[a.Path] = true
		}
	}
	d.report.Fetch.forget(restored)
}

// forget takes out what the fetch reported of files which it left or, in a dry
// run, would replace.
func (f *FetchResult) forget(paths map[string]bool) {
	f.Left = slices.DeleteFunc(f.Left, func(left FailedFile) bool { return paths[left.Object] })
	f.Replaced = slices.DeleteFunc(f.Replaced, func(rel string) bool { return paths[rel] })
}

// bringOriginalsBack fetches once more where this machine's version of an archived
// path took another name, so that the receiver's version is back at the path.
func (d *nodeSyncDriver) bringOriginalsBack() {
	renamed := map[string]bool{}
	for _, c := range d.report.NodeConflicts {
		if c.Renamed && c.Archived {
			renamed[c.Path] = true
		}
	}
	if len(renamed) == 0 {
		return
	}
	d.report.Fetch.forget(renamed)
	f := d.newFetch()
	f.only, f.compared = renamed, true
	if err := f.run(); err != nil {
		f.fail("", err)
	}
}

// renameConflict records the new name first: a sync cut between the two steps
// leaves a file which the next index run lists again.
func (d *nodeSyncDriver) renameConflict(c NodeConflict) error {
	kept, err := agreedFile(c.KeptAs, d.planned[c.Path])
	if err != nil {
		return err
	}
	here := store.FileRow{Path: c.Path, Blake3: kept.Blake3, SizeBytes: d.planned[c.Path].size}
	folder, err := d.waitForFolder()
	if err != nil {
		return err
	}
	defer func() { _ = folder.Close() }()
	if err := sqlitefiles.InUse(d.localPath(c.Path), d.localPath(c.Path)); err != nil {
		return staysError{err}
	}
	taken, err := newFolderNames(d.vol.Path).taken(c.KeptAs)
	if err != nil {
		return err
	}
	if taken != nil {
		if !HoldsContent(d.localPath(c.KeptAs), here.SizeBytes, kept.Blake3) {
			return fmt.Errorf("%s: %w", c.KeptAs, taken)
		}
		return d.dropConflict(here, kept)
	}
	if err := d.store.RecordRenamed(d.ctx, d.report.RunID, d.peer(), c.Path, kept); err != nil {
		return err
	}
	return d.moveUnused(c.Path, c.KeptAs)
}

// dropConflict takes this machine's version away from its path, where an earlier
// fetch brought the receiver's copy of it already.
func (d *nodeSyncDriver) dropConflict(here store.FileRow, kept store.AgreedFile) error {
	if !HoldsContent(d.localPath(here.Path), here.SizeBytes, here.Blake3) {
		return errEditedHere
	}
	if err := d.store.RecordRenamed(d.ctx, d.report.RunID, d.peer(), here.Path, kept); err != nil {
		return err
	}
	if _, err := d.setAside(here.Path); err != nil {
		return err
	}
	d.report.Fetch.KeptBytes += here.SizeBytes
	return nil
}
