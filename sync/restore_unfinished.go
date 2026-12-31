package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"filippo.io/age"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// errSomeFailed ends a restore which worked through its whole list and couldn't
// bring back every file.
var errSomeFailed = errors.New("failed")

// lackingError is the failure of a file which the source doesn't have, or has
// only damaged.
type lackingError struct{ error }

func (e lackingError) Unwrap() error { return e.error }

func sourceLacks(err error) bool {
	var lacking lackingError
	return errors.As(err, &lacking)
}

// sourceReadError is err, a failure to read a file of a destination, marked
// where it says that the destination lacks the file. A key file without the key
// of the file says nothing about it.
func sourceReadError(err error) error {
	var damaged undecryptableError
	var otherKey *age.NoIdentityMatchError
	gone := errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, errUnexpectedKind)
	if gone || errors.As(err, &damaged) && !errors.As(err, &otherKey) {
		return lackingError{err}
	}
	return err
}

// confirmSource counts no file of a restore as lacking where the destination has
// stopped showing the volume's marker, as a disk that was unplugged does.
func confirmSource(ctx context.Context, tr transport, dest *config.Destination, names namer, volume string, rep *Report) {
	if rep.lacked > 0 && requireVolumeMarkers(ctx, tr, dest, names, []string{volume}) != nil {
		rep.lacked = 0
	}
}

// markUnfinished claims the folder where the restore has to, and records in its
// marker that it waits for this restore. It returns what to do after the restore.
func markUnfinished(ctx context.Context, s *store.Store, vol *config.Volume, run restoreRun, claim, reached bool, rep *Report) (func(), error) {
	done := func() {}
	switch {
	case claim && reached:
		if err := claimFolder(ctx, s, vol, run.unfinished); err != nil {
			return done, err
		}
		return func() { unclaimIfNothingLanded(vol, rep) }, nil
	case !claim && run.unfinished != "":
		return done, volmark.SetUnfinishedRestore(vol.Path, run.unfinished)
	}
	return done, nil
}

// settle ends the unfinished state of a restore of the whole folder which
// succeeded, or which only lacks files that its source lacks. It gives the
// latter up first: see store.GiveUpRestore.
func (run restoreRun) settle(ctx context.Context, s *store.Store, rep *Report, runErr error) {
	wentThrough := errors.Is(runErr, errSomeFailed) && ctx.Err() == nil && rep.lacked == rep.Transfer.Errors
	if run.unfinished == "" || runErr != nil && !wentThrough {
		return
	}
	ctx = context.WithoutCancel(ctx)
	gone, err := run.giveUp(ctx, s, rep.lacking)
	if err == nil {
		err = volmark.SetUnfinishedRestore(run.root, "")
	}
	if errors.Is(err, volmark.ErrMissing) {
		err = nil
	}
	if err != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("the folder still waits for this restore: %v", err))
		return
	}
	rep.UnfinishedRestore = ""
	warnFiles(rep, gone, "%s lacks, or has only damaged, %d file(s) of this folder, such as %s: the restore no longer waits for them, "+
		"and no deletion of them is sent. A later sync or restore brings back each one that a machine or destination still has")
}

// giveUp records as missing those of the paths where nothing is on the disk, and
// returns them.
func (run restoreRun) giveUp(ctx context.Context, s *store.Store, paths []string) ([]string, error) {
	var gone []string
	for _, rel := range paths {
		_, err := os.Lstat(filepath.Join(run.root, filepath.FromSlash(rel)))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			gone = append(gone, rel)
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	if err := s.GiveUpRestore(ctx, run.volID, run.id, gone); err != nil {
		return nil, err
	}
	return gone, s.FillUnknownFolderHashes(ctx, run.volID, run.id)
}
