package keys

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"filippo.io/age"
)

const fileHeader = "# squirrel key file. A copy of this file is the recovery kit.\n"

// AddKey returns the new content of a key file: content as it is, then a
// newly generated key under a comment with its number and the date of now.
// Empty content starts a new key file. Write puts the result on disk.
func AddKey(content []byte, now time.Time) ([]byte, error) {
	number := 1
	f, err := Parse(content)
	switch {
	case err == nil:
		number = len(f.keys) + 1
	case !errors.Is(err, ErrNoKey):
		return nil, err
	}
	key, err := age.GenerateHybridIdentity()
	if err != nil {
		return nil, fmt.Errorf("generate a key: %w", err)
	}
	next := bytes.NewBuffer(bytes.Clone(content))
	if len(content) == 0 {
		next.WriteString(fileHeader)
	} else if content[len(content)-1] != '\n' {
		next.WriteByte('\n')
	}
	fmt.Fprintf(next, "# key %d, created %s\n%s\n", number, now.Format(time.DateOnly), key)
	return next.Bytes(), nil
}

// Write makes content the key file at path, readable by its owner alone.
// content must start with every key of the file that is there, in the same
// order. A symlink at path stays, and its target is replaced. The file is
// replaced in one step, so an error leaves the old one whole, except the error
// that says the new one is in place: there only the flush of its folder
// failed.
func Write(path string, content []byte) error {
	next, err := Parse(content)
	if err != nil {
		return fmt.Errorf("new content of key file %s: %w", path, err)
	}
	if err := replace(path, content, next); err != nil {
		return fmt.Errorf("write key file %s: %w", path, err)
	}
	return nil
}

func replace(path string, content []byte, next *File) error {
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		target = path
	} else if err != nil {
		return err
	}
	// Opened before anything changes: a folder that can't be read can't be
	// flushed.
	folder, err := os.Open(filepath.Dir(target))
	if err != nil {
		return err
	}
	defer func() { _ = folder.Close() }()
	staged, err := stage(target, content)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staged) }()
	if err := publish(staged, target, next); err != nil {
		return err
	}
	if err := flushFolder(folder); err != nil {
		return fmt.Errorf("the new key file is in place and the new kit is the right one, but its folder could not be flushed: %w", err)
	}
	return nil
}

func stage(target string, content []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+"-*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func publish(staged, target string, next *File) error {
	current, err := os.ReadFile(target)
	if errors.Is(err, fs.ErrNotExist) {
		// Unlike a rename, a link fails if a file has appeared since.
		return os.Link(staged, target)
	}
	if err != nil {
		return err
	}
	if err := checkKeeps(next, current); err != nil {
		return err
	}
	return os.Rename(staged, target)
}

func checkKeeps(next *File, current []byte) error {
	old, err := Parse(current)
	if errors.Is(err, ErrNoKey) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the file there now can't be read as a key file: %w", err)
	}
	kept := next.Fingerprints()
	for i, want := range old.Fingerprints() {
		if i >= len(kept) || kept[i] != want {
			return fmt.Errorf("the new content lacks key %s of the file there now, or moves it", want)
		}
	}
	return nil
}

// flushFolder is a variable so that a test can make the flush fail.
var flushFolder = syncDir

// syncDir flushes a folder, so a name moved into it survives a power cut.
// Windows has no way to flush one, and some filesystems refuse.
func syncDir(dir *os.File) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := dir.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return fmt.Errorf("sync %s: %w", dir.Name(), err)
	}
	return nil
}
