package sync

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// TestPlainDestinationKeepsContentHashNames: without a crypt block there is
// no key to derive from, so the append-only layouts name artifacts by
// content hash and write no naming marker.
func TestPlainDestinationKeepsContentHashNames(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	if _, err := os.Stat(f.objectPath("alpha")); err != nil {
		t.Fatalf("object not at its content-hash name: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dst, namingMarkerName)); err == nil {
		t.Fatalf("an unencrypted destination wrote a %s marker", namingMarkerName)
	}
}

// TestKeyedNamesGolden pins the names derived under a fixed key, as the
// blake3 Python package computes them too. They are the on-remote format:
// changing a domain tag or the separator renames every stored artifact.
func TestKeyedNamesGolden(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(i)
	}
	n := namer{key: &key}
	content := mustHex(t, blake3Hex("alpha"))
	for _, tc := range []struct{ artifact, got, want string }{
		{"object", n.object(content), "21d232103b50905cffe724c56064f08f6459c275ad7e50b64b7a428f932995ed"},
		{"pack", n.pack(content), "6f0814ea8c8ab2e91052b2e493875dfa85e3103368f62e4750386bbbb051835f"},
		{"volume directory", n.volumeDir("pics"), "27a9dea6c0b5fa0dbcecea454025d2d870393d8810b7ccde84581c63ef05ca3d"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s name = %s, want %s", tc.artifact, tc.got, tc.want)
		}
	}
}

// TestKeyedNameDomainsSeparate: the same bytes under two roles derive two
// names, so the objects/, packs/, and per-volume namespaces stay
// independent even where a content hash and a pack key coincide.
func TestKeyedNameDomainsSeparate(t *testing.T) {
	dest := keyedTestDest(t)
	raw := mustHex(t, blake3Hex("alpha"))
	n := namerFor(dest)
	obj, pack := n.object(raw), n.pack(raw)
	if obj == pack {
		t.Fatalf("object and pack names collide for identical input: %s", obj)
	}
	if obj == hex.EncodeToString(raw) {
		t.Fatal("keyed object name equals the content hash")
	}
	if vol := n.volumeDir("pics"); vol == "pics" || vol == obj {
		t.Fatalf("volume directory name %q is not independently keyed", vol)
	}
	for _, name := range []string{obj, pack, n.volumeDir("pics")} {
		if len(name) != 64 {
			t.Errorf("keyed name %q is %d chars, want 64 hex", name, len(name))
		}
		if _, err := hex.DecodeString(name); err != nil {
			t.Errorf("keyed name %q is not hex: %v", name, err)
		}
	}
}

// TestKeyedNamesFollowTheKey: two destinations differing only in their
// crypt password name the same content differently, so one password's
// archive discloses nothing about another's.
func TestKeyedNamesFollowTheKey(t *testing.T) {
	raw := mustHex(t, blake3Hex("alpha"))
	a, b := keyedTestDest(t), keyedTestDest(t)
	b.Crypt.NamingKey = config.DeriveNamingKey("a-different-password", "")
	if namerFor(a).object(raw) == namerFor(b).object(raw) {
		t.Fatal("two naming keys produced one object name")
	}
}

// keyedTestDest is an encrypted content-addressed destination, for the
// naming assertions that need no remote.
func keyedTestDest(t *testing.T) *config.Destination {
	t.Helper()
	d := &config.Destination{
		Name:   "offsite",
		Type:   "sftp",
		Root:   "/data",
		Layout: config.LayoutContentAddressed,
		Crypt:  &config.Crypt{Password: "irrelevant-here"},
	}
	d.Crypt.NamingKey = config.DeriveNamingKey("hunter2", "the-salt")
	if !d.HidesArtifactNames() {
		t.Fatal("fixture destination does not hide artifact names")
	}
	return d
}

// keyedArchiveFixtures are the encrypted fixtures of both archive layouts,
// each with an established keyed root.
func keyedArchiveFixtures() map[string]func(*testing.T) *caFixture {
	return map[string]func(*testing.T) *caFixture{
		config.LayoutContentAddressed: setupContentAddressedFixture,
		config.LayoutPacked:           func(t *testing.T) *caFixture { return setupPackedFixture(t, "1KiB") },
	}
}

func mustListRuns(t *testing.T, f *caFixture) []store.Run {
	t.Helper()
	runs, err := f.store.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	return runs
}

// writeRemoteJSON materialises a JSON artifact at the destination root as
// the crypt overlay would leave it, for the gate's refusal paths.
func writeRemoteJSON(t *testing.T, f *caFixture, name string, v any) {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("encode %s: %v", name, err)
	}
	p := f.remoteBlob(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}
