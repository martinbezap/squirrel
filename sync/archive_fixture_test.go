package sync

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

func (f *nativeContentFixture) volumeID(t *testing.T) int64 {
	t.Helper()
	v, err := f.store.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatalf("GetVolumeByName: %v", err)
	}
	return v.ID
}

func (f *nativeContentFixture) row(t *testing.T, rel string) store.FileRow {
	t.Helper()
	row, err := f.store.GetByPath(context.Background(), f.volumeID(t), rel)
	if err != nil {
		t.Fatalf("GetByPath %s: %v", rel, err)
	}
	return row
}

// vector is the durability vector of "pics" on the destination.
func (f *nativeContentFixture) vector(t *testing.T) []store.DestinationRunID {
	t.Helper()
	v, err := f.store.ListDestinationRunIDs(context.Background(), f.volumeID(t), "vault")
	if err != nil {
		t.Fatalf("ListDestinationRunIDs: %v", err)
	}
	return v
}

func (f *nativeContentFixture) restore(t *testing.T, opts RestoreOptions) (Report, error) {
	t.Helper()
	return Restore(context.Background(), f.store, nil, f.pair.Volume, f.pair.Destination, opts)
}

func (f *nativeContentFixture) mtimeNs(t *testing.T, rel string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(f.src, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("stat %s: %v", rel, err)
	}
	return fi.ModTime().UnixNano()
}

// atDestination joins parts under the destination root.
func (f *nativeContentFixture) atDestination(parts ...string) string {
	return filepath.Join(append([]string{f.dst}, parts...)...)
}

func (f *nativeContentFixture) segmentPath(volume string, runID int64) string {
	return f.atDestination(volume, ManifestDirName, fmt.Sprintf("run-%d", runID))
}

func (f *nativeContentFixture) readSegment(t *testing.T, runID int64) []ManifestEntry {
	t.Helper()
	return readJSONLines[ManifestEntry](t, f.segmentPath("pics", runID))
}

func (f *nativeContentFixture) readPlacementMap(t *testing.T, runID int64) []PlacementEntry {
	t.Helper()
	return readJSONLines[PlacementEntry](t, f.atDestination(PacksDirName, fmt.Sprintf("map-%d", runID)))
}

// seedFile writes one file under the destination root, as a push of another
// layout would have left there.
func (f *nativeContentFixture) seedFile(t *testing.T, parts ...string) {
	t.Helper()
	p := f.atDestination(parts...)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("left behind"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *nativeContentFixture) seedSuccessfulRun(t *testing.T) int64 {
	t.Helper()
	ctx := context.Background()
	runID, err := f.store.BeginRun(ctx, store.RunKindSync, f.volumeID(t), "vault", false)
	if err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if err := f.store.FinishRun(ctx, runID, store.RunStatusSuccess, "", 1); err != nil {
		t.Fatalf("finish seeded run: %v", err)
	}
	return runID
}

func readJSONLines[T any](t *testing.T, path string) []T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []T
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var e T
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("parse line %q of %s: %v", line, path, err)
		}
		out = append(out, e)
	}
	return out
}

func mustReadRestored(t *testing.T, dir, rel string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read restored %s: %v", rel, err)
	}
	return string(body)
}

func blake3Hex(content string) string {
	sum := blake3.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return raw
}
