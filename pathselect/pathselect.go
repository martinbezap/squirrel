// Package pathselect holds the rules by which the paths given to a command
// name files of a volume, and those by which the config names them.
package pathselect

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Selectors are cleaned volume-relative paths. Each names the file at exactly
// that path and every file under it as a folder; "." names all.
type Selectors []string

// Clean normalises the volume-relative paths and refuses anything that could
// reach outside the volume root.
func Clean(paths []string) (Selectors, error) {
	out := make(Selectors, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			return nil, errors.New(`empty path selector (use "." to select the whole volume)`)
		}
		if filepath.IsAbs(p) {
			return nil, fmt.Errorf("selector %q must be volume-relative", p)
		}
		c := path.Clean(filepath.ToSlash(p))
		if c == ".." || strings.HasPrefix(c, "../") {
			return nil, fmt.Errorf("selector %q escapes the volume root", p)
		}
		if c == "." && strings.Contains(p, "..") {
			return nil, fmt.Errorf(`selector %q collapses to the whole volume; spell out "." to select everything`, p)
		}
		out = append(out, c)
	}
	return out, nil
}

// Match returns the first selector that names p.
func (s Selectors) Match(p string) (string, bool) {
	for _, sel := range s {
		if sel == "." || p == sel || strings.HasPrefix(p, sel+"/") {
			return sel, true
		}
	}
	return "", false
}

// Selection picks the files that selectors name and remembers which selectors
// named one. The zero Selection takes every file.
type Selection struct {
	selectors Selectors
	found     map[string]bool
}

// Select returns a Selection of what s names.
func Select(s Selectors) Selection {
	return Selection{selectors: s, found: map[string]bool{}}
}

// Takes reports whether the file at p belongs to the selection.
func (s Selection) Takes(p string) bool {
	takes := len(s.selectors) == 0
	for _, sel := range s.selectors {
		if _, ok := (Selectors{sel}).Match(p); ok {
			s.found[sel], takes = true, true
		}
	}
	return takes
}

// Covers is Takes for a file which may still be left out, so it counts for no
// selector.
func (s Selection) Covers(p string) bool {
	_, ok := s.selectors.Match(p)
	return ok || len(s.selectors) == 0
}

// Names reports whether a selector is exactly p.
func (s Selection) Names(p string) bool { return slices.Contains(s.selectors, p) }

// Selectors returns what was selected.
func (s Selection) Selectors() Selectors { return s.selectors }

// Narrowed reports whether the selection was given any selector.
func (s Selection) Narrowed() bool { return len(s.selectors) > 0 }

// Missed returns the selectors which have named none of the files so far.
func (s Selection) Missed() []string {
	return slices.DeleteFunc(slices.Clone(s.selectors), func(sel string) bool { return s.found[sel] })
}
