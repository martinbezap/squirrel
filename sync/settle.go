package sync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// settleNow is the clock by which a waiting file is due.
var settleNow = time.Now

// settleWaiting settles the files of the history which have waited their time, on
// a machine that no other syncs to. An unchanged one leaves the disk once the
// other machine has read its copy, and one that a program wrote into goes back
// into the folder. run limits it to what one sync set aside, and zero takes all.
// A dry run counts the files that wait.
func (d *nodeSyncDriver) settleWaiting(run int64) {
	if err := d.settleDue(run); err != nil {
		d.report.Warnings = append(d.report.Warnings, "look after the old files in "+HistoryDirName+": "+err.Error())
	}
}

// settleListed settles what this sync set aside and the index run after it has
// listed. With keep_replaced_for at zero that is when those files are due.
func (d *nodeSyncDriver) settleListed() {
	if d.report.RunID == 0 || d.opts.DryRun {
		return
	}
	returned := len(d.report.Fetch.Returned)
	d.settleWaiting(d.report.RunID)
	if len(d.report.Fetch.Returned) > returned {
		listFetched(d.ctx, d.store, d.vol, d.volID, d.report)
	}
}

func (d *nodeSyncDriver) settleDue(run int64) error {
	receives, err := d.store.ReceivesSyncs(d.ctx, d.volID)
	if err != nil || receives {
		return err
	}
	listedBy := int64(math.MaxInt64)
	if !d.opts.DryRun {
		listedBy = settleNow().Add(-d.vol.KeepReplacedFor).UnixNano()
	}
	due, err := d.store.ListHistoryListedBy(d.ctx, d.volID, listedBy)
	if err != nil {
		return err
	}
	if d.opts.DryRun {
		d.report.Fetch.Waiting = len(due)
		return nil
	}
	d.settleEach(due, run)
	return d.store.FillUnknownFolderHashes(d.ctx, d.volID, d.report.RunID)
}

// settleEach settles one file after the other. A failure costs its own file,
// unless the other machine stopped answering or the folder stays in use.
func (d *nodeSyncDriver) settleEach(due []store.FileRow, run int64) {
	var stay []FailedFile
	inARow := 0
	for _, row := range due {
		setAsideBy, rel, ok := store.SplitHistoryPath(row.Path)
		if d.ctx.Err() != nil || inARow == maxConsecutiveUploadFailures {
			break
		}
		if !ok || run != 0 && setAsideBy != run {
			continue
		}
		err := d.settle(row, setAsideBy, rel)
		if errors.Is(err, store.ErrVolumeLocked) {
			break
		}
		if err != nil {
			at := len(stay)
			if errors.Is(err, errNoGoodCopy) {
				at = 0
			}
			stay = slices.Insert(stay, at, FailedFile{Object: row.Path, Message: err.Error()})
		}
		if inARow++; !errors.Is(err, errNodeTransfer) {
			inARow = 0
		}
	}
	if len(stay) > 0 {
		d.report.Warnings = append(d.report.Warnings, fmt.Sprintf("%d old file(s) in %s have waited long enough and stay, such as %s: %s",
			len(stay), HistoryDirName, stay[0].Object, stay[0].Message))
	}
}

// settle looks after one due file, which run set aside from rel. A file whose
// size or time differ from its row waits for the next index run to list it.
func (d *nodeSyncDriver) settle(row store.FileRow, run int64, rel string) error {
	info, err := os.Lstat(d.localPath(row.Path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || info.Size() != row.SizeBytes || info.ModTime().UnixNano() != row.MtimeNs {
		return err
	}
	late, err := d.writtenLate(row, run, rel)
	if err != nil {
		return err
	}
	if late {
		return d.holdingWaiting(row, func() error { return d.bringBack(row.Path, run, rel) })
	}
	if err := d.probeFolder(); err != nil {
		return err
	}
	asked := row
	asked.Path = rel
	if err := d.hasContent(asked); err != nil {
		if errors.Is(err, errNoGoodCopy) {
			err = d.withWayBack(err, row.Path, run, rel)
		}
		return err
	}
	return d.holdingWaiting(row, func() error { return d.removeWaiting(row.Path) })
}

// probeFolder fails unless the machine answers that it sees nothing of an empty
// folder made in this one. Where it does see it, the file which it reads for this
// one can be the very file to remove here.
func (d *nodeSyncDriver) probeFolder() error {
	dir, err := os.MkdirTemp(d.vol.Path, volmark.ProbePrefix+"*")
	if err != nil {
		return fmt.Errorf("make an empty folder to ask %s about: %w", d.node.Name, err)
	}
	defer func() { _ = os.Remove(dir) }()
	ctx, cancel := context.WithTimeout(d.ctx, d.client.workAllowance(0))
	defer cancel()
	answers, err := d.client.held(ctx, syncproto.HeldRequest{Volume: d.vol.Name,
		Files: []syncproto.HeldFile{{Path: filepath.Base(dir), Blake3Hex: hex.EncodeToString(make([]byte, 32))}}})
	switch {
	case err != nil:
		return fmt.Errorf("%w: ask %s whether it sees this folder: %w", errNodeTransfer, d.node.Name, err)
	case len(answers) == 1 && answers[0].Why == syncproto.HeldWhyNoFile:
		return nil
	case len(answers) == 1 && answers[0].Why == syncproto.HeldWhyFolder:
		return fmt.Errorf("%s sees this very folder, so it holds no second copy of the file", d.node.Name)
	}
	return fmt.Errorf("%s gave no clear answer about whether it sees this folder", d.node.Name)
}

// withWayBack adds to why the old file at aside stays the command which puts it
// back into the folder, from where the next sync sends it.
func (d *nodeSyncDriver) withWayBack(why error, aside string, run int64, rel string) error {
	to, err := d.placeForLate(run, rel)
	if err != nil {
		return why
	}
	target := d.localPath(to)
	return fmt.Errorf("%w; to keep it, run: mkdir -p %s && mv -n %s %s && squirrel index %s", why,
		volmark.ShellQuote(filepath.Dir(target)), volmark.ShellQuote(d.localPath(aside)), volmark.ShellQuote(target), d.vol.Name)
}

// writtenLate reports whether the file of row has other content than the version
// which run took out of the index at rel. Without a record of that, as where the
// path has had the version again since, it compares with the content that the
// history listed first.
func (d *nodeSyncDriver) writtenLate(row store.FileRow, run int64, rel string) (bool, error) {
	versions, err := d.store.ListHistoryByPath(d.ctx, d.volID, rel)
	if err != nil {
		return false, fmt.Errorf("look up the versions of %s: %w", rel, err)
	}
	tookOut := false
	for _, v := range versions {
		if v.Status != store.StatusSuperseded || v.StatusChangedRunID.Int64 != run {
			continue
		}
		if bytes.Equal(v.Blake3, row.Blake3) {
			return false, nil
		}
		tookOut = true
	}
	if tookOut {
		return true, nil
	}
	listed, err := d.store.ListHistoryByPath(d.ctx, d.volID, row.Path)
	if err != nil || len(listed) == 0 {
		return false, err
	}
	return !bytes.Equal(listed[0].Blake3, row.Blake3), nil
}

// holdingWaiting takes the folder lock and lets leave take the file of row from
// its place in the history, if it is still listed there and has its bytes. Then
// the row goes, with the folders that this left empty.
func (d *nodeSyncDriver) holdingWaiting(row store.FileRow, leave func() error) error {
	folder, err := d.waitForFolder()
	if err != nil {
		return err
	}
	defer func() { _ = folder.Close() }()
	here, err := d.store.GetByPath(d.ctx, d.volID, row.Path)
	if store.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up %s: %w", row.Path, err)
	}
	at := d.localPath(row.Path)
	if here.ContentID != row.ContentID || !HoldsContent(at, row.SizeBytes, row.Blake3) {
		return nil
	}
	if err := leave(); err != nil {
		return err
	}
	for dir := filepath.Dir(at); dir != d.vol.Path; dir = filepath.Dir(dir) {
		if deletions.RemoveEmptied(dir, d.vol.Ignored) != nil {
			break
		}
	}
	return d.store.RemoveHistoryRow(d.ctx, d.volID, d.report.RunID, row.Path)
}

// removeWaiting unlinks a file of the history, unless it is a database in use.
func (d *nodeSyncDriver) removeWaiting(rel string) error {
	at := d.localPath(rel)
	if err := sqlitefiles.InUse(at, at); err != nil {
		return err
	}
	return os.Remove(at)
}

// bringBack moves a file that a program wrote into out of the history, where the
// next index run lists it as a file of the folder.
func (d *nodeSyncDriver) bringBack(aside string, run int64, rel string) error {
	if !restorablePath(rel) {
		return errUnsafePath
	}
	to, err := d.placeForLate(run, rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.localPath(to)), 0o755); err != nil {
		return fmt.Errorf("make the folder for %s: %w", to, err)
	}
	if err := d.moveUnused(aside, to); err != nil {
		return err
	}
	d.report.Fetch.Returned = append(d.report.Fetch.Returned, to)
	return nil
}

// dayOfRun is when run began, and now for one which an index made anew lacks.
func (d *nodeSyncDriver) dayOfRun(run int64) (time.Time, error) {
	began, err := d.store.GetRun(d.ctx, run)
	if store.IsNotFound(err) {
		return settleNow(), nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("look up run %d: %w", run, err)
	}
	return time.Unix(0, began.StartedAtNs), nil
}

// maxLateNames bounds the search for a free name, which a file in place of a
// folder above it would never end.
const maxLateNames = 100

// placeForLate is rel where this machine has nothing there, and otherwise the
// first free conflict name of rel, with the day run began.
func (d *nodeSyncDriver) placeForLate(run int64, rel string) (string, error) {
	self, err := d.selfName()
	if err != nil {
		return "", err
	}
	day, err := d.dayOfRun(run)
	if err != nil {
		return "", err
	}
	names := newFolderNames(d.vol.Path)
	dir, name := path.Split(rel)
	to := rel
	var why error
	for n := 1; n <= maxLateNames; n++ {
		if why, err = names.taken(to); err != nil {
			return "", err
		}
		_, err = d.store.GetByPath(d.ctx, d.volID, to)
		if why == nil && store.IsNotFound(err) {
			return to, nil
		}
		if err != nil && !store.IsNotFound(err) {
			return "", fmt.Errorf("look up %s: %w", to, err)
		}
		to = dir + syncproto.ConflictName(name, self, day, n)
	}
	return "", fmt.Errorf("no free name for %s: %w", rel, cmp.Or(why, errors.New("every one is taken")))
}
