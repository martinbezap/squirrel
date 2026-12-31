package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/volmark"
)

// TestARestoreBesideAnIndexCountsNothingAsMissing: a restore which ends during the
// walk may have brought a file after the walk had passed its folder, and one which
// starts then hasn't brought it yet.
func TestARestoreBesideAnIndexCountsNothingAsMissing(t *testing.T) {
	for name, c := range map[string]struct{ atStart, during string }{
		"ends during the walk":   {"nas", ""},
		"starts during the walk": {"", "nas"},
	} {
		t.Run(name, func(t *testing.T) {
			s := setupStore(t)
			ctx := context.Background()
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "a.txt"), "alpha")
			writeFile(t, filepath.Join(root, "b.txt"), "beta")
			opts := Options{Name: "pics"}
			if _, err := Index(ctx, s, root, opts); err != nil {
				t.Fatalf("Index: %v", err)
			}
			if err := os.Remove(filepath.Join(root, "b.txt")); err != nil {
				t.Fatal(err)
			}
			note := func(from string) {
				if err := volmark.SetUnfinishedRestore(root, from); err != nil {
					t.Error(err)
				}
			}
			note(c.atStart)
			opts.OnRunID = func(int64) { note(c.during) }

			rep, err := Index(ctx, s, root, opts)

			if err != nil || rep.Missing != 0 || rep.UnfinishedRestore != "nas" {
				t.Fatalf("Index = missing %d, unfinished from %q, %v; want nothing missing", rep.Missing, rep.UnfinishedRestore, err)
			}
			note("")
			opts.OnRunID = nil
			if rep, err := Index(ctx, s, root, opts); err != nil || rep.Missing != 1 {
				t.Fatalf("the next Index = %+v, %v; want one missing", rep, err)
			}
		})
	}
}
