package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// testKeyText is the key file of every destination the tests declare in a
// config, so two machines of one test open the same root.
const testKeyText = "AGE-SECRET-KEY-PQ-17USVN837Y6L9SGY3TA9NYJLNTXQRE3W9G4JV32YG54MGXELCQ6ZSDVXHLM\n"

// writeTestKey puts the test key file beside the config at path.
func writeTestKey(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "key.txt"), []byte(testKeyText), 0o600); err != nil {
		t.Fatal(err)
	}
}

// everyKeyChecked is offload's key check for a machine that holds every key
// and has checked its kit.
func everyKeyChecked([]string) (string, string) { return "", "" }

// recordKitCheck records a kit check of the key file content in s.
func recordKitCheck(t *testing.T, s *store.Store, content []byte) {
	t.Helper()
	k, err := keys.Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordKitCheck(context.Background(), k.Fingerprints()); err != nil {
		t.Fatal(err)
	}
}

// storedHash3 is the BLAKE3 of the file at path as it is stored.
func storedHash3(t *testing.T, path string) string {
	t.Helper()
	_, value, _ := storedProof(t, localContent, path)
	return value
}

// decryptedWithTestKey is what the file at path, stored under the test key,
// holds.
func decryptedWithTestKey(t *testing.T, path string) []byte {
	t.Helper()
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	k, err := keys.Parse([]byte(testKeyText))
	if err != nil {
		t.Fatal(err)
	}
	content, err := unsealBytes(k.Identities(), stored)
	if err != nil {
		t.Fatalf("decrypt %s: %v", path, err)
	}
	return content
}

// objectContent is what the object that holds body decrypts to, its padding
// cut off.
func (f *nativeContentFixture) objectContent(t *testing.T, body string) (string, error) {
	t.Helper()
	stored, err := os.ReadFile(f.objectPath(body))
	if err != nil {
		return "", err
	}
	k, _ := f.keyFile(t)
	content, err := unsealBytes(k.Identities(), stored)
	return strings.TrimRight(string(content), "\x00"), err
}

// putMarker writes m as the marker of volume's directory, encrypted.
func (f *nativeContentFixture) putMarker(t *testing.T, volume string, m volmark.Marker) {
	t.Helper()
	data, err := volmark.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.atDestination(volume), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.atDestination(volume, volmark.MarkerName), f.sealedFor(t, data), 0o600); err != nil {
		t.Fatal(err)
	}
}
