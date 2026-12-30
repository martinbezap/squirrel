package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestWithdrawalReachesTheFileThatIsInstalled: only the main file of a copy is
// moved into place, so a copy that another connection keeps open is refused or
// complete by that file alone.
func TestWithdrawalReachesTheFileThatIsInstalled(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "copy.db")
	writeIndexWithProof(t, path)
	other, err := openSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if got := countRows(t, path, `SELECT COUNT(*) FROM destination_run_ids WHERE verified_at_ns IS NOT NULL`); got != 1 {
		t.Fatalf("the copy starts with %d proofs, want 1", got)
	}
	var version int
	if err := other.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}

	if _, err := withdrawProofOfCopy(ctx, path, "note"); err != nil {
		return
	}

	alone := filepath.Join(t.TempDir(), "installed.db")
	main, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alone, main, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, alone, `SELECT COUNT(*) FROM destination_run_ids WHERE verified_at_ns IS NOT NULL`); got != 0 {
		t.Errorf("the installed file holds %d proofs, want none", got)
	}
	if got := countRows(t, alone, `SELECT COUNT(*) FROM runs WHERE kind = 'audit'`); got != 1 {
		t.Errorf("the installed file holds %d index restore runs, want 1", got)
	}
}

func writeIndexWithProof(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	volume, err := s.GetOrCreateVolume(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, volume.ID, "arch", self.ID, 1, VerifyMethodFingerprint, false); err != nil {
		t.Fatal(err)
	}
}

func countRows(t *testing.T, path, query string) int {
	t.Helper()
	db, err := openSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
