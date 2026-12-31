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
// the machine has now. The old one goes to the history. An archived file is
// replaced only where the machine answers that it has the old one, which can take
// as long as reading the file there, and stays without that answer.
func (f *nodeFetch) bringLater(file peerFile) error {
	if !restorablePath(file.rel) {
		return staysError{errUnsafePath}
	}
	if err := sqlitefiles.InUse(f.placer.path(file.rel), f.placer.path(file.rel)); err != nil {
		return staysError{err}
	}
	asked, err := f.askForOld(file)
	if err != nil {
		return err
	}
	n, err := f.download(file, fetchLater, func(here store.FileRow, place func() error) error {
		if asked != nil && !bytes.Equal(asked, here.Blake3) {
			return staysError{errListedSince}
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
		f.report.Fetch.KeptBytes += here.SizeBytes
		return nil
	})
	if err != nil {
		return err
	}
	f.report.Fetch.Replaced = append(f.report.Fetch.Replaced, file.rel)
	f.report.Fetch.Bytes += n
	return nil
}

// askForOld asks the machine for the version here of an archived file, and
// returns its content. It returns none where nothing is asked.
func (f *nodeFetch) askForOld(file peerFile) ([]byte, error) {
	if f.opts.DryRun || !f.mode.Archived(file.rel) {
		return nil, nil
	}
	_, here, err := f.decide(file)
	if err != nil {
		return nil, err
	}
	err = f.hasContent(here, true)
	switch {
	case errors.Is(err, errWrittenOver):
		err = staysError{fmt.Errorf("the file here stays: %w", err)}
	case errors.Is(err, errNoGoodCopy):
		err = staysError{fmt.Errorf("the file here stays: %w. Run `squirrel index %s` on %s, so that it sees what its disk has",
			err, f.vol.Name, f.node.Name)}
	}
	return here.Blake3, err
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
	errNoGoodCopy  = errors.New("doesn't have this version")
	errWrittenOver = errors.New(syncproto.HeldWhyWrittenOver)
)

// hasContent fails unless the machine has read the content of old on its disk, at
// that path or another one of the volume, and, with notWrittenOver, never wrote
// other content over it at that path.
func (d *nodeSyncDriver) hasContent(old store.FileRow, notWrittenOver bool) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.client.workAllowance(old.SizeBytes))
	defer cancel()
	answers, err := d.client.held(ctx, syncproto.HeldRequest{Volume: d.vol.Name, Read: true, NotWrittenOver: notWrittenOver,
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
	if answers[0].Why == syncproto.HeldWhyWrittenOver {
		return fmt.Errorf("%s %w: %w", d.node.Name, errNoGoodCopy, errWrittenOver)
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
