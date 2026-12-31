package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

var (
	// ErrIndexInUse refuses to replace an index another process has open.
	ErrIndexInUse = errors.New("another squirrel process has this index open: stop the agent, close the dashboard and the terminal interface, wait for or end any other command, then run this command again")
	// ErrIndexBeingReplaced refuses to open an index while its file is replaced.
	ErrIndexBeingReplaced = errors.New("a db restore or a whole-computer restore replaces this index: wait until it has ended, then run this command again")
)

// LockIndex holds the index at path alone, for a caller that replaces its file,
// until the returned lock is closed or the process ends. Every open Store shares
// it, so beside one it returns ErrIndexInUse at once. It leaves the index
// unopened, so a damaged or missing one can be locked.
func LockIndex(path string) (io.Closer, error) {
	return lockIndex(path, false)
}

func lockIndex(path string, shared bool) (io.Closer, error) {
	file, err := IndexFile(path)
	if err != nil {
		return nil, fmt.Errorf("take the index lock: %w", err)
	}
	lock, held, err := lockFile(file+".index.lock", shared)
	switch {
	case err != nil:
		return nil, fmt.Errorf("take the index lock: %w", err)
	case held && shared:
		return nil, ErrIndexBeingReplaced
	case held:
		return nil, ErrIndexInUse
	}
	return lock, nil
}

// ErrAgentRunning refuses a second agent on an index.
var ErrAgentRunning = errors.New("another squirrel agent already runs on this index: stop it, then start the agent again")

// LockAgent reserves the index at path for one agent, until the returned lock
// is closed or the process ends, however it ends. It returns ErrAgentRunning at
// once where an agent holds it, and leaves the index unopened.
func LockAgent(path string) (io.Closer, error) {
	file, err := IndexFile(path)
	if err != nil {
		return nil, fmt.Errorf("take the agent lock: %w", err)
	}
	lock, held, err := lockFile(file+".agent.lock", false)
	if held {
		return nil, ErrAgentRunning
	}
	if err != nil {
		return nil, fmt.Errorf("take the agent lock: %w", err)
	}
	return lock, nil
}

// maxLinks bounds the chain of symbolic links IndexFile follows.
const maxLinks = 40

// IndexFile is the file the index at path lives in: path with its symbolic
// links followed, also where the file they lead to is missing.
func IndexFile(path string) (string, error) {
	path = filepath.Clean(path)
	for range maxLinks {
		file, err := filepath.EvalSymlinks(path)
		if !errors.Is(err, fs.ErrNotExist) {
			return file, err
		}
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, filepath.Base(path))
		target, err := os.Readlink(path)
		if err != nil {
			return path, nil
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		path = target
	}
	return "", fmt.Errorf("%s: too many symbolic links", path)
}
