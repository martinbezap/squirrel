package sync

import (
	"encoding/hex"
	"os"
	"testing"

	"github.com/mbertschler/squirrel/keys"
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

// TestKeyedNamesGolden pins the names of the key file whose naming key and
// object name the keys package pins, as the blake3 Python package computes
// them too. They are the on-remote format: changing a domain tag or the
// separator renames every stored artifact.
func TestKeyedNamesGolden(t *testing.T) {
	k, err := keys.Parse([]byte("AGE-SECRET-KEY-PQ-17USVN837Y6L9SGY3TA9NYJLNTXQRE3W9G4JV32YG54MGXELCQ6ZSDVXHLM\n"))
	if err != nil {
		t.Fatal(err)
	}
	naming := k.NamingKey()
	n := namer{key: &naming}
	content := mustHex(t, blake3Hex("squirrel test content"))
	for _, tc := range []struct{ artifact, got, want string }{
		{"object", n.object(content), "b5e91a87065625af827f8ce13d6761b5eea366622ffa88fcab854cb587bba0fd"},
		{"pack", n.pack(content), "c44da656500b9e2b41d17f6212a62e257db412fa41da4d2414d337a913d3e4a7"},
		{"volume directory", n.volumeDir("pics"), "8b1e91244ccf229e0ce8a3b10ce472d141dbc433b83cdf86c79587df810f01c4"},
		{"marker check", n.marker(), "ff56c0b5d1ba1a5cae2d2868704f5604b457c5a7bdf412b22e510562eea78de2"},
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
