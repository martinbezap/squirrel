package sync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// bringLater replaces the version here, which both machines had, with the one
// the machine has now. The old one leaves the disk where the machine answered that
// it has it, which can take as long as reading the file there. An archived file is
// replaced only after that answer, and stays without it.
func (f *nodeFetch) bringLater(file peerFile) error {
	if !restorablePath(file.rel) {
		return staysError{errUnsafePath}
	}
	archived := f.mode.Archived(file.rel)
	var asked store.FileRow
	var answer error
	ask := func(here store.FileRow) {
		if asked = here; archived {
			answer = f.hasContent(here)
		} else {
			answer = f.confirm(here)
		}
	}
	if err := sqlitefiles.InUse(f.placer.path(file.rel), f.placer.path(file.rel)); err != nil {
		return staysError{err}
	}
	n, err := f.download(file, fetchLater, ask, func(here store.FileRow, place func() error) error {
		if !bytes.Equal(asked.Blake3, here.Blake3) {
			return staysError{errListedSince}
		}
		if archived && errors.Is(answer, errNoGoodCopy) {
			return staysError{fmt.Errorf("the file here stays: %w. If it was changed on %s itself, rename it there and run `squirrel index %s`", answer, f.node.Name, f.vol.Name)}
		}
		if archived && answer != nil {
			return answer
		}
		at := f.placer.path(file.rel)
		old, err := os.Lstat(at)
		if err != nil || !HoldsContent(at, here.SizeBytes, here.Blake3) {
			return staysError{errEditedHere}
		}
		aside, err := f.setAside(file.rel)
		if err != nil {
			return err
		}
		if err := place(); err != nil {
			return errors.Join(err, f.putBack(aside, file.rel))
		}
		if err := os.Chmod(at, old.Mode().Perm()); err != nil {
			f.report.Warnings = append(f.report.Warnings, fmt.Sprintf("give the new version of %s the permissions of the old one: %v", file.rel, err))
		}
		f.dropAside(aside, here, answer)
		return nil
	})
	if err != nil {
		return err
	}
	f.report.Fetch.Replaced = append(f.report.Fetch.Replaced, file.rel)
	f.report.Fetch.Bytes += n
	return nil
}

// setAside moves the file at rel to this run's history in the folder, as
// moveUnused does.
func (d *nodeSyncDriver) setAside(rel string) (aside string, err error) {
	aside, err = freeHistoryPath(filepath.Join(d.vol.Path, HistoryDirName), d.report.RunID, rel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(aside), 0o755); err != nil {
		return "", fmt.Errorf("make the history folder for %s: %w", rel, err)
	}
	if err := d.moveUnused(rel, d.inFolder(aside)); err != nil {
		return "", fmt.Errorf("move the old version of %s to the history: %w", rel, err)
	}
	return aside, nil
}

// beforeRename runs between the first look at a file and its rename.
var beforeRename = func() {}

// moveUnused renames a file of the folder and replaces none, unless it is a
// database in use. It looks, renames and looks again: a program which has the
// database by then gets its name back.
func (d *nodeSyncDriver) moveUnused(rel, to string) error {
	at, moved := d.localPath(rel), d.localPath(to)
	if err := cmp.Or(sqlitefiles.InUse(at, at), sqlitefiles.InUse("", moved)); err != nil {
		return staysError{err}
	}
	beforeRename()
	if err := d.renameInFolder(rel, to); err != nil {
		return err
	}
	if err := sqlitefiles.InUse(moved, at); err != nil {
		return errors.Join(staysError{err}, d.renameInFolder(to, rel))
	}
	return nil
}

// putBack undoes setAside, unless another file took the path.
func (d *nodeSyncDriver) putBack(aside, rel string) error {
	return d.renameInFolder(d.inFolder(aside), rel)
}

// renameInFolder renames a file of the folder and replaces none.
func (d *nodeSyncDriver) renameInFolder(from, to string) error {
	root, err := os.OpenRoot(d.vol.Path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return renameNoReplace(root, filepath.FromSlash(from), filepath.FromSlash(to))
}

var (
	errStaysAnyway = errors.New("other machines sync to this one")
	errNotAsked    = errors.New("the other machine was not asked for it")
	errNoGoodCopy  = errors.New("doesn't have this version")
)

// confirm asks the machine for old before this one removes its copy. The answer
// takes as long as the machine reads the file, so nobody holds the folder meanwhile.
func (d *nodeSyncDriver) confirm(old store.FileRow) error {
	receives, err := d.store.ReceivesSyncs(d.ctx, d.volID)
	if err != nil {
		return err
	}
	if receives {
		return errStaysAnyway
	}
	return d.hasContent(old)
}

// dropAside removes a version set aside, if the bytes there are still those of
// old and confirmed, the answer of confirm, is nil. Otherwise it stays, and so it
// does wherever other machines sync to this one.
func (d *nodeSyncDriver) dropAside(aside string, old store.FileRow, confirmed error) {
	receives, err := d.store.ReceivesSyncs(d.ctx, d.volID)
	if err == nil && receives {
		return
	}
	d.unlinkAside(aside, old, cmp.Or(err, confirmed))
}

// unlinkAside removes a version set aside, if the bytes there are still those of old
// and err is nil. Otherwise it stays, and the report says why.
func (d *nodeSyncDriver) unlinkAside(aside string, old store.FileRow, err error) {
	if err == nil && !HoldsContent(aside, old.SizeBytes, old.Blake3) {
		err = errors.New("it changed meanwhile")
	}
	if err == nil {
		err = os.Remove(aside)
	}
	if err != nil {
		d.report.Fetch.Kept = append(d.report.Fetch.Kept, FailedFile{Object: d.inFolder(aside), Message: err.Error()})
		return
	}
	for dir := filepath.Dir(aside); dir != d.vol.Path; dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			return
		}
	}
}

// hasContent fails unless the machine has read the content of old on its disk, at
// that path or another one of the volume.
func (d *nodeSyncDriver) hasContent(old store.FileRow) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.client.workAllowance(old.SizeBytes))
	defer cancel()
	answers, err := d.client.held(ctx, syncproto.HeldRequest{Volume: d.vol.Name, Read: true,
		Files: []syncproto.HeldFile{{Path: old.Path, Blake3Hex: hex.EncodeToString(old.Blake3)}}})
	if err != nil {
		return fmt.Errorf("%w: ask %s for it: %w", errNodeTransfer, d.node.Name, err)
	}
	if len(answers) != 1 {
		return fmt.Errorf("%s gave %d answers for this version", d.node.Name, len(answers))
	}
	if answers[0].Held || answers[0].Why == syncproto.HeldWhyMoved {
		return nil
	}
	return fmt.Errorf("%s %w: %s", d.node.Name, errNoGoodCopy, Printable(answers[0].Why))
}

func (d *nodeSyncDriver) localPath(rel string) string {
	return filepath.Join(d.vol.Path, filepath.FromSlash(rel))
}

// inFolder is the volume-relative path of abs, a file below the volume's folder.
func (d *nodeSyncDriver) inFolder(abs string) string {
	rel, err := filepath.Rel(d.vol.Path, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(rel)
}
