package main

import (
	"database/sql"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/zeebo/blake3"
	_ "modernc.org/sqlite"
)

// openWithoutSquirrel gets a file that is stored on its own back from an
// encrypted destination, by the steps of section 5 of design/native-crypt.md:
// the kit, the destination's files, age, BLAKE3 and SQLite. This file imports
// no squirrel package.
func openWithoutSquirrel(t *testing.T, kit, root, destination, volume, path string) []byte {
	t.Helper()
	name := namesFrom(t, kit)
	snapshots := filepath.Join(root, name("volume", []byte(volume)), ".squirrel-index")
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) == 0 {
		t.Fatalf("snapshots in %s: %d, %v", snapshots, len(entries), err)
	}
	index := filepath.Join(t.TempDir(), "index.db")
	newest := filepath.Join(snapshots, entries[len(entries)-1].Name())
	if err := os.WriteFile(index, decryptWithKit(t, kit, newest), 0o600); err != nil {
		t.Fatal(err)
	}
	size, hash := lookUp(t, index, destination, volume, path)

	content := decryptWithKit(t, kit, filepath.Join(root, "objects", name("object", hash)))[:size]
	if got := blake3.Sum256(content); hex.EncodeToString(got[:]) != hex.EncodeToString(hash) {
		t.Fatalf("%s/%s does not hash to what the snapshot says", volume, path)
	}
	return content
}

// namesFrom returns the names on the destination, keyed by the kit's first key.
func namesFrom(t *testing.T, kit string) func(kind string, data []byte) string {
	t.Helper()
	var first string
	for _, line := range strings.Split(kit, "\n") {
		if strings.HasPrefix(line, "AGE-SECRET-KEY-PQ-1") {
			first = strings.TrimSpace(line)
			break
		}
	}
	key := make([]byte, 32)
	blake3.DeriveKey("squirrel destination artifact naming v2", []byte(first), key)
	return func(kind string, data []byte) string {
		h, err := blake3.NewKeyed(key)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = h.Write(append([]byte(kind+"\x00"), data...))
		return hex.EncodeToString(h.Sum(nil))
	}
}

func decryptWithKit(t *testing.T, kit, path string) []byte {
	t.Helper()
	identities, err := age.ParseIdentities(strings.NewReader(kit))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	plain, err := age.Decrypt(f, identities...)
	if err != nil {
		t.Fatalf("decrypt %s: %v", path, err)
	}
	content, err := io.ReadAll(plain)
	if err != nil {
		t.Fatalf("decrypt %s: %v", path, err)
	}
	return content
}

// lookUp asks a snapshot for one file's size and BLAKE3.
func lookUp(t *testing.T, index, destination, volume, path string) (size int64, hash []byte) {
	t.Helper()
	db, err := sql.Open("sqlite", index)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var packed bool
	err = db.QueryRow(`
		SELECT c.size_bytes, c.blake3, EXISTS (SELECT 1 FROM pack_members m
		         JOIN remote_packs r ON r.pack_id = m.pack_id
		        WHERE m.content_id = c.id AND r.destination = ?)
		  FROM files f
		  JOIN folders d ON d.id = f.folder_id
		  JOIN volumes v ON v.id = d.volume_id
		  JOIN contents c ON c.id = f.content_id
		 WHERE v.name = ? AND f.status IN ('present', 'offloaded')
		   AND CASE d.path WHEN '' THEN f.name ELSE d.path || '/' || f.name END = ?`,
		destination, volume, path).Scan(&size, &hash, &packed)
	if err != nil || packed {
		t.Fatalf("look up %s/%s: packed = %v, %v; want a file stored on its own", volume, path, packed, err)
	}
	return size, hash
}
