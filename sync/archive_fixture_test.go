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

	"github.com/mbertschler/squirrel/keys"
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
	return Restore(context.Background(), f.store, f.pair.Volume, f.pair.Destination, opts)
}

func (f *nativeContentFixture) mtimeNs(t *testing.T, rel string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(f.src, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("stat %s: %v", rel, err)
	}
	return fi.ModTime().UnixNano()
}

// atDestination is where parts lie under the destination root. A volume's
// directory and the hex key of an object or a pack are given in the clear.
func (f *nativeContentFixture) atDestination(parts ...string) string {
	out := append([]string{f.dst}, parts...)
	names := testNames()
	switch {
	case len(parts) == 0:
	case parts[0] == "pics" || parts[0] == "docs":
		out[1] = names.volumeDir(parts[0])
	case len(parts) == 2 && len(parts[1]) == 64 && parts[0] == ObjectsDirName:
		out[2] = names.object(decodedHex(parts[1]))
	case len(parts) == 2 && len(parts[1]) == 64 && parts[0] == PacksDirName:
		out[2] = names.pack(decodedHex(parts[1]))
	}
	return filepath.Join(out...)
}

// testNames is how the test key names what it stores.
func testNames() namer {
	k, err := keys.Parse([]byte(testKeyText))
	if err != nil {
		panic(err)
	}
	naming := k.NamingKey()
	return namer{key: &naming}
}

func decodedHex(s string) []byte {
	raw, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return raw
}

func (f *nativeContentFixture) segmentPath(volume string, runID int64) string {
	return f.atDestination(volume, ManifestDirName, fmt.Sprintf("run-%d", runID))
}

func (f *nativeContentFixture) readSegment(t *testing.T, runID int64) []ManifestEntry {
	t.Helper()
	return parseJSONLines[ManifestEntry](t, f.decrypted(t, f.segmentPath("pics", runID)))
}

func (f *nativeContentFixture) readPlacementMap(t *testing.T, runID int64) []PlacementEntry {
	t.Helper()
	return parseJSONLines[PlacementEntry](t, f.decrypted(t, f.atDestination(PacksDirName, fmt.Sprintf("map-%d", runID))))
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
	runID, err := f.store.BeginRun(ctx, store.RunKindSync, f.volumeID(t), "vault")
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
	return parseJSONLines[T](t, data)
}

func parseJSONLines[T any](t *testing.T, data []byte) []T {
	t.Helper()
	var out []T
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var e T
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("parse line %q: %v", line, err)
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
