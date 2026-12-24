// Package keys reads, creates and extends squirrel's key file: the hybrid
// post-quantum age identities that open an encrypted destination, oldest
// first. A copy of the file is the recovery kit. What AddKey renders is an
// age identity file, so stock age reads it.
//
// No error of this package holds any part of a line it was given.
package keys

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"filippo.io/age"
	"github.com/zeebo/blake3"
)

// namingContext separates the naming key from every other use of a key.
const namingContext = "squirrel destination artifact naming v2"

// ErrNoKey reports a key file or kit that holds no key.
var ErrNoKey = errors.New("no key in it")

// File is a parsed key file or recovery kit. It holds at least one key.
type File struct {
	keys []*age.HybridIdentity
}

// Path is where the key file of the config file at configPath lies.
func Path(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "key.txt")
}

// Read parses the key file at path. When there is no file, the error matches
// fs.ErrNotExist.
func Read(path string) (*File, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	f, err := Parse(content)
	if err != nil {
		return nil, fmt.Errorf("key file %s: %w", path, err)
	}
	return f, nil
}

// Parse reads the bytes of a key file or kit: one hybrid key per line, with
// comments, blank lines and white space around a line ignored. Any other line
// is refused by its number, and so are a comment that holds a secret key and a
// key that appears twice. Without a key it returns ErrNoKey.
func Parse(content []byte) (*File, error) {
	var f File
	lineOf := map[string]int{}
	for i, line := range strings.Split(string(content), "\n") {
		line, number := strings.TrimSpace(line), i+1
		if strings.HasPrefix(line, "#") {
			// A joined line would hide its key, and a later write drop it.
			if strings.Contains(strings.ToUpper(line), "AGE-SECRET-KEY-") {
				return nil, fmt.Errorf("line %d: a key inside a comment; put it on a line of its own", number)
			}
			continue
		}
		if line == "" {
			continue
		}
		key, err := parseKey(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", number, err)
		}
		// Keys are added at the end, so the later copy is the one to delete.
		if first, repeated := lineOf[line]; repeated {
			return nil, fmt.Errorf("line %d repeats the key of line %d; delete line %d", number, first, number)
		}
		lineOf[line] = number
		f.keys = append(f.keys, key)
	}
	if len(f.keys) == 0 {
		return nil, ErrNoKey
	}
	return &f, nil
}

// parseKey keeps age's own errors to itself, since they quote their input.
func parseKey(line string) (*age.HybridIdentity, error) {
	switch {
	case strings.HasPrefix(line, "AGE-SECRET-KEY-PQ-1"):
		key, err := age.ParseHybridIdentity(line)
		if err != nil {
			return nil, errors.New("a hybrid key that is cut off or mistyped")
		}
		return key, nil
	case strings.HasPrefix(line, "AGE-SECRET-KEY-1"):
		return nil, errors.New("a classic X25519 key; only hybrid post-quantum keys are accepted")
	case strings.HasPrefix(line, "age1"):
		return nil, errors.New("a public key (recipient) where a secret key belongs")
	default:
		return nil, errors.New("neither a key, a comment nor blank; look for invisible characters, such as a byte order mark")
	}
}

// Fingerprints names every key in order: 16 hex digits of the BLAKE3 hash of
// its public half as age prints it.
func (f *File) Fingerprints() []string {
	prints := make([]string, len(f.keys))
	for i, key := range f.keys {
		sum := blake3.Sum256([]byte(key.Recipient().String()))
		prints[i] = hex.EncodeToString(sum[:8])
	}
	return prints
}

// NamingKey is the key of the artifact names on a destination, derived from
// the first key, so adding a key leaves every name as it is.
func (f *File) NamingKey() [32]byte {
	var naming [32]byte
	blake3.DeriveKey(namingContext, []byte(f.keys[0].String()), naming[:])
	return naming
}

// Recipient is what every new file is encrypted to: the public half of the
// last key.
func (f *File) Recipient() *age.HybridRecipient {
	return f.keys[len(f.keys)-1].Recipient()
}

// Identities is every key, for age.Decrypt: a file from before a key was
// added opens with an older one. The String method of each returns the secret
// key, so printing the result shows every key.
func (f *File) Identities() []age.Identity {
	identities := make([]age.Identity, len(f.keys))
	for i, key := range f.keys {
		identities[i] = key
	}
	return identities
}

// NeededKeys are the fingerprints of the keys that a file which the key opener
// opens needs: the first key, which names it, and opener, once when both are
// the same.
func (f *File) NeededKeys(opener string) []string {
	return slices.Compact([]string{f.Fingerprints()[0], opener})
}

// SealingKeys are the NeededKeys of a new file, which the last key opens.
func (f *File) SealingKeys() []string {
	prints := f.Fingerprints()
	return f.NeededKeys(prints[len(prints)-1])
}

// IdentitiesNotingOpener is Identities, setting opener to the fingerprint of
// the key that unwraps a file's header.
func (f *File) IdentitiesNotingOpener(opener *string) []age.Identity {
	identities := f.Identities()
	for i, fingerprint := range f.Fingerprints() {
		identities[i] = notingIdentity{Identity: identities[i], fingerprint: fingerprint, opener: opener}
	}
	return identities
}

type notingIdentity struct {
	age.Identity
	fingerprint string
	opener      *string
}

func (n notingIdentity) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	fileKey, err := n.Identity.Unwrap(stanzas)
	if err == nil {
		*n.opener = n.fingerprint
	}
	return fileKey, err
}
