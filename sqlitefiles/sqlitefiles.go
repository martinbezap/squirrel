// Package sqlitefiles knows the SQLite databases of a synced folder: which files
// beside them stay on their machine, and when a program works on one.
package sqlitefiles

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	wal     = "-wal"
	shm     = "-shm"
	journal = "-journal"
)

// Endings are what SQLite adds to the name of a database to name the files it
// keeps beside it.
var Endings = []string{wal, shm, journal}

// WalOrShm reports whether rel is named like a write-ahead log or its shared
// memory file, which stay on their machine.
func WalOrShm(rel string) bool {
	return strings.HasSuffix(rel, wal) || strings.HasSuffix(rel, shm)
}

// SideFile reports whether the file at rel stays on its machine: every -wal and
// -shm file, and a -journal file whose database is in there.
func SideFile[V any](rel string, there map[string]V) bool {
	if database, ok := strings.CutSuffix(rel, journal); ok {
		_, found := there[database]
		return found
	}
	return WalOrShm(rel)
}

// InUse says why a sync or an offload leaves the database at path alone, and is
// nil where it may go on. file is where the database lies now, which differs after
// a rename, and is empty where there is none. Its locks are asked for where a
// -wal or -journal file is beside it.
func InUse(file, path string) error {
	beside := false
	for _, side := range []string{path + wal, path + journal} {
		there, writes := look(side)
		if writes {
			return fmt.Errorf("%s holds writes which the database may lack", filepath.Base(side))
		}
		beside = beside || there
	}
	if file == "" || !beside {
		return nil
	}
	return unlocked(file)
}

// look reports whether the file side is there, and whether it starts with
// anything but a zero byte or can't be read.
func look(side string) (there, writes bool) {
	f, err := os.OpenFile(side, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENAMETOOLONG) {
		return false, false
	}
	if err != nil {
		return true, true
	}
	defer func() { _ = f.Close() }()
	var first [1]byte
	_, err = f.Read(first[:])
	return true, first[0] != 0 || err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EISDIR)
}

// unlocked fails where another process holds one of the locks which SQLite takes
// on a database, or where that can't be asked.
func unlocked(file string) error {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0x40000000, Len: 512}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock); err != nil {
		return fmt.Errorf("can't ask whether a program has it open: %w", err)
	}
	if lock.Type != syscall.F_UNLCK {
		return errors.New("a program has it open")
	}
	return nil
}
