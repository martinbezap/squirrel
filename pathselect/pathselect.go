// Package pathselect holds the rules by which the paths given to a command
// name files of a volume.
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

// Pick returns the items whose path s names, and the selectors which name none
// of them.
func Pick[T any](s Selectors, items []T, pathOf func(T) string) (picked []T, missed Selectors) {
	for _, item := range items {
		if _, ok := s.Match(pathOf(item)); ok {
			picked = append(picked, item)
		}
	}
	for _, sel := range s {
		one := Selectors{sel}
		if !slices.ContainsFunc(picked, func(item T) bool { _, ok := one.Match(pathOf(item)); return ok }) {
			missed = append(missed, sel)
		}
	}
	return picked, missed
}
