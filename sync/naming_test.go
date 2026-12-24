package sync

import (
	"encoding/hex"
	"os"
	"testing"
)

// TestPlainDestinationKeepsContentHashNames: an unencrypted destination names
// its artifacts by content hash.
func TestPlainDestinationKeepsContentHashNames(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	if _, err := os.Stat(f.objectPath("alpha")); err != nil {
		t.Fatalf("object not at its content-hash name: %v", err)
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
	n := namer{key: &[32]byte{1}}
	raw := mustHex(t, blake3Hex("alpha"))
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

// TestKeyedNamesFollowTheKey: two keys name the same content differently, so
// one archive's names disclose nothing about another's.
func TestKeyedNamesFollowTheKey(t *testing.T) {
	raw := mustHex(t, blake3Hex("alpha"))
	a, b := namer{key: &[32]byte{1}}, namer{key: &[32]byte{2}}
	if a.object(raw) == b.object(raw) {
		t.Fatal("two naming keys produced one object name")
	}
}
