package sync

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// entriesAtDestination lists every file and directory under the destination
// root.
func (f *nativeContentFixture) entriesAtDestination(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(f.dst, func(p string, _ fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && p != f.dst {
			out = append(out, strings.TrimPrefix(p, f.dst+string(filepath.Separator)))
		}
		return err
	})
	if err != nil {
		t.Fatalf("walk destination: %v", err)
	}
	return out
}

// TestPushRefusesWipedRootWithUploadRecords: a root wiped without a
// `squirrel destination reset` and re-marked looks like a fresh start, but
// the upload records still claim its content. Starting over would skip
// every recorded object, write a segment mapping paths onto bytes that are
// gone, and close the run as success, so the push refuses instead. A reset
// clears the records and lifts the refusal.
func TestPushRefusesWipedRootWithUploadRecords(t *testing.T) {
	for _, threshold := range []string{"1B", "1MiB"} {
		t.Run(threshold, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, threshold)
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)

			if err := os.RemoveAll(f.dst); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(f.atDestination("pics"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := volmark.Write(f.atDestination("pics"), volmark.Marker{Volume: "pics"}); err != nil {
				t.Fatal(err)
			}
			markersOnly := f.entriesAtDestination(t)

			rep, err := f.push(t, Options{})
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "destination reset") {
				t.Fatalf("push to a wiped root: err = %v, want a refusal naming `destination reset`", err)
			}
			if rep.Status != store.RunStatusRefused {
				t.Fatalf("Status = %q, want refused", rep.Status)
			}
			if after := f.entriesAtDestination(t); !slices.Equal(after, markersOnly) {
				t.Fatalf("the refused push wrote to the root: %v, want only the markers %v", after, markersOnly)
			}

			if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
				t.Fatalf("ResetDestination: %v", err)
			}
			if rep := f.mustPush(t); rep.Transfer.Transferred == 0 && threshold == "1B" {
				t.Fatalf("push after reset transferred nothing: %+v", rep.Transfer)
			}
		})
	}
}
