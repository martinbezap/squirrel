package sync

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// DeletionResult is what a sync with a machine told it about files deleted here.
type DeletionResult struct {
	// Sent names the files which the machine deleted, for a dry run those it would.
	Sent []string
	// Kept names those it didn't delete: it has another version there, or can't keep
	// the content.
	Kept []string
	// Waiting names those which this machine hasn't sent, until a person confirms
	// them, and Why says what makes them wait.
	Waiting []string
	Why     string
	// Outdated names the files here which the machine knows as deleted. The next sync
	// removes them.
	Outdated []string
	// Staying names the files here which the machine knows as deleted and which this
	// sync did not remove, and why.
	Staying []FailedFile
}

func (r DeletionResult) staying() map[string]bool {
	paths := map[string]bool{}
	for _, f := range r.Staying {
		paths[f.Object] = true
	}
	return paths
}

// WhyWaiting says how many deletions of the volume wait, why, and what to do.
func (r DeletionResult) WhyWaiting(volume string) string {
	return deletions.Sentence(volume, len(r.Waiting), r.Why)
}

// collectDeletions lists the files deleted here which the receiver may still have,
// and those deleted elsewhere of which it hasn't heard. The first ones are recorded
// as told before they are sent: one put back after a lost answer then counts as put
// back on purpose.
func (d *nodeSyncDriver) collectDeletions() ([]syncproto.DeletedFile, error) {
	if d.agreesOnNothing {
		return nil, nil
	}
	if from, err := volmark.UnfinishedRestore(d.vol.Path); err != nil || from != "" {
		return nil, err
	}
	found, err := deletions.Find(d.ctx, d.store, d.vol.Path, d.peer(), d.mode, d.opts.ConfirmDeletions)
	if err != nil {
		return nil, err
	}
	untold, err := d.store.ListUntold(d.ctx, d.peer())
	if err != nil {
		return nil, err
	}
	for _, file := range found.Waiting {
		d.report.Deletions.Waiting = append(d.report.Deletions.Waiting, file.Path)
	}
	d.report.Deletions.Why = found.Why
	d.deleting = map[string][]byte{}
	var told []store.AgreedFile
	for _, file := range found.Ready {
		d.deleting[file.Path] = file.Had
		told = append(told, store.AgreedFile{Path: file.Path, Blake3: file.Blake3})
	}
	for _, file := range untold {
		d.deleting[file.Path] = nil
	}
	var sent []syncproto.DeletedFile
	for _, file := range slices.Concat(told, untold) {
		sent = append(sent, syncproto.DeletedFile{Path: file.Path, Blake3Hex: hex.EncodeToString(file.Blake3)})
	}
	if d.opts.DryRun {
		return sent, nil
	}
	return sent, d.store.AgreeDeleted(d.ctx, d.peer(), told)
}

// recordDeletions records the files which the receiver has deleted. Where another
// program holds the folder, the next sync asks again.
func (d *nodeSyncDriver) recordDeletions(answers []syncproto.PlanDisposition) error {
	var deleted []syncproto.PlanDisposition
	for _, a := range answers {
		if _, sent := d.deleting[a.Path]; !sent {
			continue
		}
		if a.Disposition == syncproto.DispositionDeleted {
			deleted = append(deleted, a)
			d.report.Deletions.Sent = append(d.report.Deletions.Sent, a.Path)
		} else {
			d.report.Deletions.Kept = append(d.report.Deletions.Kept, a.Path)
		}
	}
	if d.opts.DryRun || len(deleted) == 0 {
		return nil
	}
	folder, err := d.waitForFolder()
	if errors.Is(err, store.ErrVolumeLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = folder.Close() }()
	for _, a := range deleted {
		if err := d.recordDeletion(a); err != nil {
			return err
		}
	}
	return d.store.FillUnknownFolderHashes(d.ctx, d.volID, d.report.RunID)
}

// recordDeletion leaves a file that was put back meanwhile, which the next sync
// sends.
func (d *nodeSyncDriver) recordDeletion(a syncproto.PlanDisposition) error {
	had := d.deleting[a.Path]
	if had == nil {
		digest, err := hex.DecodeString(a.Blake3Hex)
		if err != nil {
			return err
		}
		return d.store.AgreeDeleted(d.ctx, d.peer(), []store.AgreedFile{{Path: a.Path, Blake3: digest}})
	}
	row, err := d.store.GetByPath(d.ctx, d.volID, a.Path)
	if err != nil && !store.IsNotFound(err) {
		return err
	}
	if err == nil && row.Status != store.StatusMissing {
		return nil
	}
	return d.store.RecordDeletion(d.ctx, d.report.RunID, d.peer(), store.AgreedFile{Path: a.Path, Blake3: had})
}

// deletionAction is what a fetch does with one file that the machine knows as
// deleted.
type deletionAction int

const (
	// deletionLeft leaves the path to the push, which decides.
	deletionLeft deletionAction = iota
	// deletionKnown records that both machines know the path as deleted.
	deletionKnown
	// deletionHeard records the deletion of a file that is gone from here too.
	deletionHeard
	// deletionDone removes the file here.
	deletionDone
)

// standsAt reports whether anything is at rel, or can't be ruled out.
func (f *nodeFetch) standsAt(rel string) bool {
	_, err := os.Lstat(f.localPath(rel))
	return !errors.Is(err, fs.ErrNotExist)
}

// decideDeletion decides for a path at which the machine deleted file. It returns
// this machine's row, or one with the machine's content where it has none. The deletion
// concerns a file here which is the deleted version, or the one last agreed on. A machine
// without the file hears of the deletion as well: one added there later is then put
// back on purpose.
func (f *nodeFetch) decideDeletion(file peerFile) (deletionAction, store.FileRow, error) {
	agreed, err := f.agreedOn(file.rel)
	if err != nil {
		return deletionLeft, store.FileRow{}, err
	}
	here, err := f.store.GetByPath(f.ctx, f.volID, file.rel)
	if store.IsNotFound(err) {
		here = store.FileRow{Path: file.rel, Blake3: file.digest}
	} else if err != nil {
		return deletionLeft, here, fmt.Errorf("look up %s: %w", file.rel, err)
	}
	same := bytes.Equal(here.Blake3, file.digest)
	concerns := same || bytes.Equal(here.Blake3, agreed.Blake3)
	switch state := deletions.StateOf(here.Status, agreed); {
	case state == deletions.PutBack, state == deletions.Deleted, state == deletions.FreedAndDeleted:
		return deletionLeft, here, nil
	case state == deletions.Freed, here.Status == "":
		if concerns && !f.standsAt(file.rel) {
			return deletionKnown, here, nil
		}
	case here.Status == store.StatusMissing:
		if state != deletions.Unshared || same || !f.standsAt(file.rel) {
			return deletionHeard, here, nil
		}
	case concerns:
		return deletionDone, here, nil
	}
	return deletionLeft, here, nil
}

// sortOutDeleted puts one deleted file of the machine's list where it belongs.
func (f *nodeFetch) sortOutDeleted(e syncproto.DeletedFile) error {
	file, err := peerFileOf(f.node.Name, syncproto.FileEntry{Path: e.Path, Blake3Hex: e.Blake3Hex})
	if err != nil || f.vol.Ignored.Has(file.rel) || sqlitefiles.WalOrShm(file.rel) || f.only != nil {
		return err
	}
	what, here, err := f.decideDeletion(file)
	switch what {
	case deletionKnown:
		f.deleted = append(f.deleted, store.AgreedFile{Path: here.Path, Blake3: here.Blake3})
	case deletionHeard, deletionDone:
		f.remove = append(f.remove, file)
	}
	return err
}

var errNotAsListed = errors.New("the file here was moved or deleted since the last index run")

// staysHere notes why a file stays which was deleted on another machine.
func (f *nodeFetch) staysHere(rel string, why error) {
	f.report.Deletions.Staying = append(f.report.Deletions.Staying, FailedFile{Object: rel, Message: why.Error()})
}

// removeDeleted moves a file which was deleted on another machine to the history,
// once this one has seen that the bytes are those of the version it knows. Where no
// machine syncs to this one, the other one has to have them.
func (f *nodeFetch) removeDeleted(file peerFile) error {
	if !restorablePath(file.rel) {
		return staysError{errUnsafePath}
	}
	what, here, err := f.decideDeletion(file)
	if err != nil || what == deletionLeft {
		return err
	}
	if what == deletionDone && !f.keeper {
		err := f.hasContent(here, false)
		if errors.Is(err, errNoGoodCopy) {
			err = fmt.Errorf("%w. Run `squirrel index %s` on %s: it ends this, or says what else is wrong", err, f.vol.Name, f.node.Name)
		}
		if err != nil {
			return staysError{err}
		}
	}
	if !f.opts.DryRun {
		if err := f.takeAway(file, what); err != nil {
			return err
		}
	}
	if what == deletionDone {
		f.report.Fetch.Removed = append(f.report.Fetch.Removed, file.rel)
	}
	return nil
}

// takeAway moves the file to the history, where there is one, and records the
// deletion. It refuses where decideDeletion no longer answers want.
func (f *nodeFetch) takeAway(file peerFile, want deletionAction) error {
	folder, err := f.waitForFolder()
	if err != nil {
		return err
	}
	defer func() { _ = folder.Close() }()
	what, here, err := f.decideDeletion(file)
	if err != nil {
		return err
	}
	if what != want {
		return staysError{errListedSince}
	}
	aside := ""
	if what == deletionDone {
		if there, err := f.disk.StillFile(file.rel); err != nil || !there {
			return staysError{errNotAsListed}
		}
		if !HoldsContent(f.localPath(file.rel), here.SizeBytes, here.Blake3) {
			return staysError{errEditedHere}
		}
		if aside, err = f.setAside(file.rel); err != nil {
			return err
		}
	}
	err = f.store.RecordDeletion(f.ctx, f.report.RunID, f.peer(), store.AgreedFile{Path: file.rel, Blake3: here.Blake3})
	if err != nil && aside != "" {
		return errors.Join(err, f.putBack(aside, file.rel))
	}
	f.recorded = true
	if aside != "" && err == nil {
		f.disk.Removed(file.rel, f.vol.Ignored)
		f.report.Fetch.KeptBytes += here.SizeBytes
	}
	return err
}

// prepare looks at what a sync has to know about this machine before it compares any
// file.
func (f *nodeFetch) prepare() error {
	var err error
	if f.keeper, err = f.store.ReceivesSyncs(f.ctx, f.volID); err != nil {
		return err
	}
	f.report.Fetch.KeptNote = keptNote(f.vol, f.keeper)
	return f.compareLastOffload()
}

func keptNote(vol *config.Volume, keeper bool) string {
	switch {
	case keeper:
		return "kept in " + HistoryDirName
	case vol.KeepReplacedFor > 0:
		return "kept in " + HistoryDirName + " for at least " + vol.KeepReplacedText()
	}
	return ""
}

func (f *nodeFetch) compareLastOffload() error {
	var older bool
	if f.opts.DryRun {
		knows, err := deletions.KnowsLastOffload(f.ctx, f.store, f.vol.Path)
		if err != nil {
			return err
		}
		older, f.agreesOnNothing = !knows, !knows
	} else {
		var err error
		if older, err = f.forgetBeforeLastOffload(); err != nil {
			return err
		}
	}
	if older {
		f.report.Warnings = append(f.report.Warnings, "the index of this machine does not show the end of the last offload of the folder: "+
			"files deleted here and not synced yet are not deleted elsewhere")
	}
	return nil
}

// forgetBeforeLastOffload is deletions.ForgetBeforeLastOffload under the folder's
// offload lock, which everyone who writes the marker holds. Where another holds
// it, the index forgets and the marker stays as it is, so that the next sync
// forgets again.
func (f *nodeFetch) forgetBeforeLastOffload() (bool, error) {
	knows, err := deletions.KnowsLastOffload(f.ctx, f.store, f.vol.Path)
	if err != nil || knows {
		return false, err
	}
	lock, err := f.store.LockOffload(f.volID)
	if errors.Is(err, store.ErrOffloadRunning) {
		return true, f.store.ForgetSharedState(f.ctx, f.volID)
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	return deletions.ForgetBeforeLastOffload(f.ctx, f.store, f.vol.Path, f.volID, f.report.RunID)
}
