package sync

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/sqlitefiles"
)

// restorePlacer lands restored files in a target tree. Each file streams
// into a temporary file beside its path while it is hashed, is checked,
// stamped and flushed, and is then renamed over the path: a crash never
// leaves a half-written file at a path, and bytes that fail their check
// never reach one. With preserve, a file the path already held first moves
// into .squirrel-restore-history/run-<id>/, or run-<id>-2/ and so on, without
// replacing anything there; without it, that file stays and the restored one
// fails. A file one restore left content at is never
// replaced with other content under another spelling of its name, as a disk
// that folds names would.
type restorePlacer struct {
	target   string
	runID    int64
	preserve bool
	// inFolder is set where target is the volume's own folder.
	inFolder bool
	// restore is set in a restore, and unset in a sync's fetch.
	restore, dryRun bool
	// landed maps the folded spelling of each path holding its content to
	// that path.
	landed  map[string]string
	cleared map[string]bool
	// replaced holds each path whose file moved to the restore history.
	replaced map[string]bool
	// enter, when set, calls rename, which gives a staged file its place, and
	// does what goes with it. It may refuse.
	enter func(rename func() error) error
}

// place writes the bytes r yields to rel, stamped with mtime. want, when
// set, is the BLAKE3 they must hash to; nil places them unchecked. It
// returns how many bytes it placed.
func (pl *restorePlacer) place(rel string, r io.Reader, want []byte, mtime time.Time) (int64, error) {
	dst := pl.path(rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, fmt.Errorf("create target dir: %w", err)
	}
	if err := pl.clearLeftovers(filepath.Dir(dst)); err != nil {
		return 0, fmt.Errorf("restore %s: clear the leftovers of an interrupted restore: %w", rel, err)
	}
	if err := refuseNonRegularTarget(rel, dst); err != nil {
		return 0, err
	}
	if err := pl.refuseSharedName(rel, want); err != nil {
		return 0, err
	}
	tmp, n, err := stageRestored(dst, r, want, mtime)
	if err != nil {
		return 0, fmt.Errorf("restore %s: %w", rel, err)
	}
	if err := pl.commit(rel, dst, tmp); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	pl.land(rel)
	return n, nil
}

func (pl restorePlacer) land(rel string) {
	pl.landed[foldedName(rel)] = rel
}

func (pl restorePlacer) hasLanded(file string) bool {
	rel, err := filepath.Rel(pl.target, file)
	if err != nil {
		return false
	}
	_, ok := pl.landed[foldedName(filepath.ToSlash(rel))]
	return ok
}

func foldedName(rel string) string {
	return nameFolding{caseless: true, normless: true}.key(rel)
}

// refuseSharedName fails when the disk holds rel and a path restored before
// it as one file, with content other than want.
func (pl restorePlacer) refuseSharedName(rel string, want []byte) error {
	other, ok := pl.landed[foldedName(rel)]
	if !ok || other == rel {
		return nil
	}
	a, errA := os.Lstat(pl.path(other))
	b, errB := os.Lstat(pl.path(rel))
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		return nil
	}
	if digest, err := hashLocalFile(pl.path(rel)); err == nil && bytes.Equal(digest, want) {
		return nil
	}
	return fmt.Errorf("refusing to write %s: this disk holds it and %s, restored just before, as one file — restore to a disk that tells the two names apart", rel, other)
}

// clearLeftovers removes, the first time a restore places a file into dir,
// the staged files killed restores left there. A file holds found right is one
// of the restore's own, whatever its name.
func (pl *restorePlacer) clearLeftovers(dir string) error {
	if pl.cleared[dir] {
		return nil
	}
	if pl.cleared == nil {
		pl.cleared = map[string]bool{}
	}
	pl.cleared[dir] = true
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		file := filepath.Join(dir, e.Name())
		if e.Type().IsRegular() && index.IsStagedRestore(e.Name()) && !pl.hasLanded(file) {
			if rmErr := os.Remove(file); !errors.Is(rmErr, os.ErrNotExist) {
				err = errors.Join(err, rmErr)
			}
		}
	}
	return err
}

// HoldsContent reports whether the regular file at path has size bytes hashing
// to want.
func HoldsContent(path string, size int64, want []byte) bool {
	if !holdsSize(path, size) {
		return false
	}
	digest, err := hashLocalFile(path)
	return err == nil && bytes.Equal(digest, want)
}

// holdsSize reports whether a regular file of size bytes is at path.
func holdsSize(path string, size int64) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == size
}

// settled reports whether rel needs no fetch. A path which holds size bytes
// hashing to want already counts as correct. Without preserve, a path which
// holds anything else, or lies below a file, fails, unless this restore put it
// there under another spelling, which place answers for. So does a side file
// whose database is on the disk in a version this restore neither placed nor
// found right, which takes the database to be judged first. Where no file is at
// rel, the files beside it move away first, so a restored one of them can land.
func (pl restorePlacer) settled(rep *Report, rel string, size int64, want []byte) bool {
	if HoldsContent(pl.path(rel), size, want) {
		pl.land(rel)
		rep.Transfer.Checked++
		return true
	}
	if _, err := os.Lstat(pl.path(rel)); errors.Is(err, os.ErrNotExist) && !pl.dryRun {
		if err := pl.moveSideFiles(rel, func() error { return nil }); err != nil {
			recordRestoreFailure(rep, rel, err)
			return true
		}
	}
	if pl.preserve || pl.hasLanded(pl.path(rel)) {
		return false
	}
	info, err := os.Lstat(pl.path(rel))
	switch {
	case errors.Is(err, syscall.ENOTDIR):
		err = errors.New("a file is where a folder of this path belongs, and it stays")
	case err == nil:
		err = pl.keptError(info)
	default:
		err = pl.sideFileError(rel)
	}
	if err != nil {
		recordRestoreFailure(rep, rel, err)
	}
	return err != nil
}

// databaseOf is the path of the SQLite database whose changes the file at rel
// holds, by its name.
func databaseOf(rel string) (string, bool) {
	for _, ending := range sqlitefiles.Endings {
		if db, ok := strings.CutSuffix(rel, ending); ok {
			return db, true
		}
	}
	return "", false
}

// sideFileError fails a side file whose database the disk holds, unless this
// restore placed that or found it right: the next program that opens a database
// of another version works the side file into it, and its newer content is lost.
func (pl restorePlacer) sideFileError(rel string) error {
	db, ok := databaseOf(rel)
	if !ok || pl.hasLanded(pl.path(db)) {
		return nil
	}
	if info, err := os.Lstat(pl.path(db)); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return fmt.Errorf("left out: it belongs to %s, and the one on the disk is another version or isn't named here", path.Base(db))
}

// databasesFirst moves the side files of databases to the end, so that settled
// judges each after its database.
func databasesFirst[T any](files []T, name func(T) string) {
	rank := func(f T) int {
		if _, side := databaseOf(name(f)); side {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(files, func(a, b T) int { return cmp.Compare(rank(a), rank(b)) })
}

// keptError says that what is at a path stays. --in-place replaces a regular
// file in the volume's folder.
func (pl restorePlacer) keptError(info fs.FileInfo) error {
	msg := "something else is at this path, and it stays"
	if pl.inFolder && info.Mode().IsRegular() {
		msg += "; --in-place replaces it and keeps the old file under " + RestoreHistoryDirName + "/"
	}
	return errors.New(msg)
}

func (pl restorePlacer) path(rel string) string {
	return filepath.Join(pl.target, filepath.FromSlash(rel))
}

// stageRestored streams r into a fresh temporary file beside dst while
// hashing it, and returns the file's name once its bytes check out, carry
// mtime, and are flushed to disk.
func stageRestored(dst string, r io.Reader, want []byte, mtime time.Time) (string, int64, error) {
	f, err := os.CreateTemp(filepath.Dir(dst), ".squirrel-restore-*")
	if err != nil {
		return "", 0, err
	}
	h := blake3.New()
	n, err := io.CopyBuffer(io.MultiWriter(f, h), r, make([]byte, copyBufferSize))
	if err == nil && want != nil && !bytes.Equal(h.Sum(nil), want) {
		err = lackingError{fmt.Errorf("the bytes hash to %s, want %s", hex.EncodeToString(h.Sum(nil)), hex.EncodeToString(want))}
	}
	if err == nil {
		err = os.Chtimes(f.Name(), mtime, mtime)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", 0, err
	}
	return f.Name(), n, nil
}

// commit renames the staged file to rel, never over a file. A restore which
// preserves what it replaces first moves a file rel holds aside.
func (pl restorePlacer) commit(rel, dst, tmp string) error {
	root, err := os.OpenRoot(filepath.Dir(dst))
	if err != nil {
		return fmt.Errorf("place %s: %w", rel, err)
	}
	defer func() { _ = root.Close() }()
	if err := pl.takePath(rel, dst, tmp, root); err != nil {
		return err
	}
	return syncLocalDir(filepath.Dir(dst))
}

func (pl restorePlacer) takePath(rel, dst, tmp string, root *os.Root) error {
	if pl.restore {
		if err := pl.sideFileError(rel); err != nil {
			return err
		}
	}
	if pl.preserve {
		err := pl.moveSideFiles(rel, func() error {
			_, err := pl.backupExisting(rel, dst)
			return err
		})
		if err != nil {
			return err
		}
	}
	rename := func() error {
		err := renameNoReplace(root, filepath.Base(tmp), filepath.Base(dst))
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("place %s: another file is at this path, and it stays: %w", rel, err)
		}
		if err != nil {
			return fmt.Errorf("place %s: %w", rel, err)
		}
		return nil
	}
	if pl.enter != nil {
		return pl.enter(rename)
	}
	return rename()
}

// backupExisting moves an existing regular file at dst under the
// restore-history subtree so an in-place restore never destroys prior
// bytes — the local-side counterpart of a mirror's .squirrel-history. The
// caller has already refused any non-regular destination, so dst is absent
// or a regular file here.
func (pl restorePlacer) backupExisting(rel, dst string) (string, error) {
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("stat existing %s: %w", rel, err)
	}
	backup, err := pl.freeHistoryPath(rel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(backup), 0o755); err != nil {
		return "", fmt.Errorf("create restore-history dir: %w", err)
	}
	if err := os.Rename(dst, backup); err != nil {
		return "", fmt.Errorf("preserve overwritten %s: %w", rel, err)
	}
	pl.replaced[rel] = true
	return backup, nil
}

// moveSideFiles moves what SQLite keeps beside a database at rel to the restore
// history, unless this restore put it there or found it right, and calls then.
// Where a move or then fails, the moved files go back.
func (pl restorePlacer) moveSideFiles(rel string, then func() error) (err error) {
	for _, ending := range sqlitefiles.Endings {
		side := pl.path(rel + ending)
		info, statErr := os.Lstat(side)
		if statErr != nil || !info.Mode().IsRegular() || pl.hasLanded(side) {
			continue
		}
		kept, moveErr := pl.backupExisting(rel+ending, side)
		if moveErr != nil {
			return moveErr
		}
		defer func() {
			if _, taken := os.Lstat(side); err != nil && errors.Is(taken, os.ErrNotExist) {
				delete(pl.replaced, rel+ending)
				err = errors.Join(err, os.Rename(kept, side))
			}
		}()
	}
	return then()
}

// warnReplaced says how many files on disk the restore moved to its history, and
// where they are.
func (pl restorePlacer) warnReplaced(rep *Report) {
	if len(pl.replaced) > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("replaced or moved away %d file(s) on disk; the old ones are in %s/run-%d/", len(pl.replaced), RestoreHistoryDirName, pl.runID))
	}
}

func (pl restorePlacer) freeHistoryPath(rel string) (string, error) {
	return freeHistoryPath(filepath.Join(pl.target, RestoreHistoryDirName), pl.runID, rel)
}

// freeHistoryPath returns the first of run-<id>/, run-<id>-2/, run-<id>-3/ in
// history that holds nothing at rel. A run id comes round again when the index
// is installed again from the same snapshot.
func freeHistoryPath(history string, runID int64, rel string) (string, error) {
	run := filepath.Join(history, "run-"+strconv.FormatInt(runID, 10))
	dir := run
	for n := 2; ; n++ {
		free := filepath.Join(dir, filepath.FromSlash(rel))
		_, err := os.Lstat(free)
		if errors.Is(err, os.ErrNotExist) {
			return free, nil
		}
		if err != nil {
			return "", fmt.Errorf("find a place in %s for %s: %w", history, rel, err)
		}
		dir = run + "-" + strconv.Itoa(n)
	}
}

// refuseNonRegularTarget refuses to write when the destination already
// exists as anything other than a regular file — a symlink, device, fifo,
// socket, or directory — and reports it: squirrel replaces only a plain
// file it can preserve. An absent path or a regular file is allowed.
func refuseNonRegularTarget(rel, dst string) error {
	info, err := os.Lstat(dst)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat target %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to write %s: destination already exists as a non-regular file (%s) — squirrel will not follow or replace it", rel, info.Mode().Type())
	}
	return nil
}

// syncLocalDir flushes a directory of this machine, so a name moved into
// it survives a power cut.
func syncLocalDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s to sync it: %w", dir, err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil && !dirSyncUnsupported(err) {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}
