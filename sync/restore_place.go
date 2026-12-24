package sync

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/zeebo/blake3"
)

// restorePlacer lands restored files in a target tree. Each file streams
// into a temporary file beside its path while it is hashed, is checked,
// flushed and stamped, and is then renamed over the path: a crash never
// leaves a half-written file at a path, and bytes that fail their check
// never reach one. With preserve, a file the path already held first moves
// into .squirrel-restore-history/run-<id>/, without replacing anything there.
type restorePlacer struct {
	target   string
	runID    int64
	preserve bool
}

// place writes the bytes r yields to rel, stamped with mtime. want, when
// set, is the BLAKE3 they must hash to; nil places them unchecked. It
// returns how many bytes it placed.
func (pl restorePlacer) place(rel string, r io.Reader, want []byte, mtime time.Time) (int64, error) {
	dst := pl.path(rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, fmt.Errorf("create target dir: %w", err)
	}
	if err := refuseNonRegularTarget(rel, dst); err != nil {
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
	return n, nil
}

// holds reports whether rel already holds size bytes hashing to want, so
// a restore can leave it as it is.
func (pl restorePlacer) holds(rel string, size int64, want []byte) bool {
	dst := pl.path(rel)
	fi, err := os.Lstat(dst)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != size {
		return false
	}
	digest, err := hashLocalFile(dst)
	return err == nil && bytes.Equal(digest, want)
}

func (pl restorePlacer) path(rel string) string {
	return filepath.Join(pl.target, filepath.FromSlash(rel))
}

// createStaged creates dst's staging file beside it, in place of one a killed
// restore left there: the name derives from dst's.
func createStaged(dst string) (*os.File, error) {
	name := filepath.Join(filepath.Dir(dst), ".squirrel-restore-"+stagingKey(filepath.Base(dst))[:16])
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove the leftover of an interrupted restore: %w", err)
	}
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// stageRestored streams r into a temporary file beside dst while hashing it,
// and returns the file's name once its bytes check out, are flushed to disk,
// and carry mtime.
func stageRestored(dst string, r io.Reader, want []byte, mtime time.Time) (string, int64, error) {
	f, err := createStaged(dst)
	if err != nil {
		return "", 0, err
	}
	wrote, err := f.Stat()
	var n int64
	if err == nil {
		n, err = writeStaged(f, r, want)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	own, claimErr := claimStaged(f.Name(), wrote)
	if err == nil {
		err = claimErr
	}
	if err == nil {
		err = os.Chtimes(own, mtime, mtime)
	}
	if err != nil {
		if claimErr == nil {
			_ = os.Remove(own)
		}
		return "", 0, err
	}
	return own, n, nil
}

// writeStaged copies r into f, checks the bytes against want and flushes them.
func writeStaged(f *os.File, r io.Reader, want []byte) (int64, error) {
	h := blake3.New()
	n, err := io.CopyBuffer(io.MultiWriter(f, h), r, make([]byte, copyBufferSize))
	if err != nil {
		return n, err
	}
	if want != nil && !bytes.Equal(h.Sum(nil), want) {
		return n, fmt.Errorf("the bytes hash to %s, want %s", hex.EncodeToString(h.Sum(nil)), hex.EncodeToString(want))
	}
	return n, f.Sync()
}

// claimStaged moves the staged file from the name every restore of its path
// shares to one of this restore's own, so that stamping and placing it reach
// the file wrote describes and no other. Another restore's file goes back to
// the shared name.
func claimStaged(shared string, wrote fs.FileInfo) (string, error) {
	errTaken := errors.New("another restore is writing this file")
	own := shared + "-" + strconv.FormatUint(rand.Uint64(), 36)
	if err := os.Rename(shared, own); errors.Is(err, os.ErrNotExist) {
		return "", errTaken
	} else if err != nil {
		return "", err
	}
	held, err := os.Lstat(own)
	if err != nil {
		return "", err
	}
	if !os.SameFile(wrote, held) {
		return "", errors.Join(errTaken, os.Rename(own, shared))
	}
	return own, nil
}

// commit renames the staged file over rel, first moving a file rel holds
// aside when the restore preserves what it replaces.
func (pl restorePlacer) commit(rel, dst, tmp string) error {
	if pl.preserve {
		if err := pl.backupExisting(rel, dst); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("place %s: %w", rel, err)
	}
	return syncLocalDir(filepath.Dir(dst))
}

// backupExisting moves an existing regular file at dst under the
// restore-history subtree so an in-place restore never destroys prior
// bytes — the local-side counterpart of a mirror's .squirrel-history. The
// caller has already refused any non-regular destination, so dst is absent
// or a regular file here.
func (pl restorePlacer) backupExisting(rel, dst string) error {
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat existing %s: %w", rel, err)
	}
	backup, err := pl.freeHistoryPath(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(backup), 0o755); err != nil {
		return fmt.Errorf("create restore-history dir: %w", err)
	}
	if err := os.Rename(dst, backup); err != nil {
		return fmt.Errorf("preserve overwritten %s: %w", rel, err)
	}
	return nil
}

// freeHistoryPath returns the first of run-<id>/, run-<id>-2/, run-<id>-3/ in
// the restore history that holds nothing at rel. A run id comes round again
// when the index is installed again from the same snapshot.
func (pl restorePlacer) freeHistoryPath(rel string) (string, error) {
	run := filepath.Join(pl.target, RestoreHistoryDirName, "run-"+strconv.FormatInt(pl.runID, 10))
	dir := run
	for n := 2; ; n++ {
		backup := filepath.Join(dir, filepath.FromSlash(rel))
		_, err := os.Lstat(backup)
		if errors.Is(err, os.ErrNotExist) {
			return backup, nil
		}
		if err != nil {
			return "", fmt.Errorf("stat restore history for %s: %w", rel, err)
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
