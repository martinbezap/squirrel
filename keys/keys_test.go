package keys

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zeebo/blake3"
)

// Throwaway keys, made for these tests with age-keygen.
const (
	testKey    = "AGE-SECRET-KEY-PQ-17USVN837Y6L9SGY3TA9NYJLNTXQRE3W9G4JV32YG54MGXELCQ6ZSDVXHLM"
	testKeyTag = "e36c236747601290"
)

func mustParse(t *testing.T, content string) *File {
	t.Helper()
	f, err := Parse([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestPath(t *testing.T) {
	got := Path(filepath.Join("some", "folder", "squirrel.toml"))
	if want := filepath.Join("some", "folder", "key.txt"); got != want {
		t.Fatalf("Path = %q, want %q", got, want)
	}
}

// The expected values come from a second implementation: the public half from
// `age-keygen -y`, the hashes from Python's blake3 package.
//
//	blake3(public_half).hexdigest()[:16]
//	blake3(key, derive_key_context="squirrel destination artifact naming v2")
//	blake3(b"object\x00" + blake3(b"squirrel test content").digest(), key=naming_key)
func TestVectors(t *testing.T) {
	const (
		namingKey  = "01170b4c68d7bd96e9991d37be82d86c714613be029eede7b65c5f8488745d32"
		objectName = "b5e91a87065625af827f8ce13d6761b5eea366622ffa88fcab854cb587bba0fd"
	)
	f := mustParse(t, testKey)
	if got := f.Fingerprints(); !slices.Equal(got, []string{testKeyTag}) {
		t.Errorf("fingerprints = %v, want [%s]", got, testKeyTag)
	}
	naming := f.NamingKey()
	if got := hex.EncodeToString(naming[:]); got != namingKey {
		t.Errorf("naming key = %s, want %s", got, namingKey)
	}
	h, err := blake3.NewKeyed(naming[:])
	if err != nil {
		t.Fatal(err)
	}
	content := blake3.Sum256([]byte("squirrel test content"))
	_, _ = h.Write(append([]byte("object\x00"), content[:]...))
	if got := hex.EncodeToString(h.Sum(nil)); got != objectName {
		t.Errorf("object name = %s, want %s", got, objectName)
	}
}

func TestParseTakesAKitFromAPasswordManager(t *testing.T) {
	for name, content := range map[string]string{
		"bare key":                testKey,
		"comments and blanks":     "# a comment\n\n" + testKey + "\n\n# another\n",
		"carriage returns":        "# a comment\r\n\r\n" + testKey + "\r\n",
		"no newline at the end":   "# a comment\n" + testKey,
		"white space around":      "  \t" + testKey + "  \t\n   \n  # indented\n",
		"non-breaking space":      "\u00a0" + testKey + "\u00a0\n",
		"comment with other text": "# an age1 public key in a comment\n" + testKey + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := mustParse(t, content)
			if got := f.Fingerprints(); !slices.Equal(got, []string{testKeyTag}) {
				t.Fatalf("fingerprints = %v, want [%s]", got, testKeyTag)
			}
		})
	}
}

func TestParseWithoutAKey(t *testing.T) {
	for _, content := range []string{"", "\n\n", "# only a comment\r\n  \n"} {
		if _, err := Parse([]byte(content)); !errors.Is(err, ErrNoKey) {
			t.Errorf("Parse(%q) = %v, want ErrNoKey", content, err)
		}
	}
}

func TestReadTellsAMissingFileApart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.txt")
	_, err := Read(path)
	if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNoKey) {
		t.Fatalf("Read of a missing file = %v, want fs.ErrNotExist alone", err)
	}
	if err := os.WriteFile(path, []byte("# no key yet\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Read(path)
	if !errors.Is(err, ErrNoKey) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Read of a file without a key = %v, want ErrNoKey alone", err)
	}
	if err := os.WriteFile(path, []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Fingerprints(); !slices.Equal(got, []string{testKeyTag}) {
		t.Fatalf("fingerprints = %v, want [%s]", got, testKeyTag)
	}
}

func TestLacking(t *testing.T) {
	if got := Lacking([]string{"aa", "bb", "cc"}, []string{"cc", "aa", "dd"}); !slices.Equal(got, []string{"bb"}) {
		t.Fatalf("Lacking = %v, want [bb]", got)
	}
	if got := Lacking(nil, nil); got != nil {
		t.Fatalf("Lacking of nothing = %v", got)
	}
}
