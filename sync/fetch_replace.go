package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// bringLater replaces the version here, which both machines had, with the one
// the machine has now. The old one leaves the disk once the machine has it.
func (f *nodeFetch) bringLater(file peerFile) error {
	if !restorablePath(file.rel) {
		return staysError{errUnsafePath}
	}
	n, err := f.download(file, fetchLater, func(here store.FileRow, place func() error) error {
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
		f.dropAside(aside, here)
		return nil
	})
	if err != nil {
		return err
	}
	f.report.Fetch.Replaced = append(f.report.Fetch.Replaced, file.rel)
	f.report.Fetch.Bytes += n
	return nil
}

// setAside moves the file at rel to this run's history in the folder.
func (d *nodeSyncDriver) setAside(rel string) (aside string, err error) {
	aside, err = freeHistoryPath(filepath.Join(d.vol.Path, HistoryDirName), d.report.RunID, rel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(aside), 0o755); err != nil {
		return "", fmt.Errorf("make the history folder for %s: %w", rel, err)
	}
	if err := os.Rename(d.localPath(rel), aside); err != nil {
		return "", fmt.Errorf("move the old version of %s to the history: %w", rel, err)
	}
	return aside, nil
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

// dropAside removes a version set aside, if the bytes there are still those of
// old and the machine answers that it has them. Otherwise it stays, and so it
// does wherever other machines sync to this one.
func (d *nodeSyncDriver) dropAside(aside string, old store.FileRow) {
	receives, err := d.store.ReceivesSyncs(d.ctx, d.volID)
	if err == nil && receives {
		return
	}
	if err == nil {
		err = d.hasContent(old)
	}
	d.unlinkAside(aside, old, err)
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

// hasContent fails unless the machine still has the content of old on its disk,
// at that path or another one of the volume.
func (d *nodeSyncDriver) hasContent(old store.FileRow) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.client.stallTimeout)
	defer cancel()
	answers, err := HeldAsker(d.node)(ctx, syncproto.HeldRequest{Volume: d.vol.Name,
		Files: []syncproto.HeldFile{{Path: old.Path, Blake3Hex: hex.EncodeToString(old.Blake3)}}})
	if err != nil {
		return fmt.Errorf("ask %s for it: %w", d.node.Name, err)
	}
	if len(answers) == 1 && (answers[0].Held || answers[0].Why == syncproto.HeldWhyMoved) {
		return nil
	}
	return fmt.Errorf("%s doesn't have this version", d.node.Name)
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
