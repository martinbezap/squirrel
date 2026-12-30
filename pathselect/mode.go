package pathselect

import (
	"path"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// The values of a folder's mode in the config.
const (
	ModeArchive = "archive"
	ModeMutable = "mutable"
)

// Mode is what the syncs of a folder may do with a file that exists, as set on the
// machine which receives them. The zero Mode is that of a folder without one, in
// which no file is archived and none is mutable.
type Mode struct {
	// Name is ModeArchive, ModeMutable or empty.
	Name string
	// MutableNames are patterns of path.Match for the file names which are mutable
	// in an archive.
	MutableNames []string
}

// Archived reports whether the file at the slash-separated path rel stays until a
// person removes it.
func (m Mode) Archived(rel string) bool { return m.Name == ModeArchive && !m.namedMutable(rel) }

// Mutable reports whether edits and deletions of the file at rel travel.
func (m Mode) Mutable(rel string) bool {
	return m.Name == ModeMutable || m.Name == ModeArchive && m.namedMutable(rel)
}

func (m Mode) namedMutable(rel string) bool {
	name := folded(path.Base(rel))
	return slices.ContainsFunc(m.MutableNames, func(pattern string) bool {
		matched, err := path.Match(folded(pattern), name)
		return err == nil && matched
	})
}

// Equal reports whether both say the same about every file.
func (m Mode) Equal(other Mode) bool {
	return m.Name == other.Name && slices.Equal(m.patterns(), other.patterns())
}

func (m Mode) patterns() []string {
	out := make([]string, len(m.MutableNames))
	for i, pattern := range m.MutableNames {
		out[i] = folded(pattern)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// String says what a folder with the mode is, as in "pictures is an archive".
func (m Mode) String() string {
	switch {
	case m.Name == ModeMutable:
		return "mutable"
	case m.Name != ModeArchive:
		return "without a mode"
	case len(m.MutableNames) > 0:
		return `an archive with mutable_names "` + strings.Join(m.MutableNames, `", "`) + `"`
	default:
		return "an archive"
	}
}

// folded is the one spelling of a file name which every case and normalisation
// variant of it shares.
func folded(name string) string {
	return strings.Map(FoldRune, norm.NFC.String(name))
}

// FoldRune maps r to the smallest rune of its simple case folding orbit, so every
// case variant of a rune maps to the same one.
func FoldRune(r rune) rune {
	least := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		least = min(least, f)
	}
	return least
}
