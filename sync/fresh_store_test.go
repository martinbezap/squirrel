package sync

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/mbertschler/squirrel/store"
)

var migratedDatabase = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "migrated")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "test.db")
	s, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	if err := s.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// openFreshStore is store.Open for a database which does not exist yet. It
// starts from a copy of one migrated database, for the tests which make a
// fixture per transport call.
func openFreshStore(path string) (*store.Store, error) {
	database, err := migratedDatabase()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, database, 0o600); err != nil {
		return nil, err
	}
	return store.Open(path)
}
