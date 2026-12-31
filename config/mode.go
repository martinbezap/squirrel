package config

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/mbertschler/squirrel/pathselect"
)

// resolveMode is the mode of a folder from its `mode` and `mutable_names` keys.
// A folder with neither has the zero Mode.
func resolveMode(name string, mutableNames []string) (pathselect.Mode, error) {
	mode := pathselect.Mode{Name: name, MutableNames: mutableNames}
	switch name {
	case "", pathselect.ModeArchive, pathselect.ModeMutable:
	default:
		return mode, fmt.Errorf("mode %q: write %q or %q", name, pathselect.ModeArchive, pathselect.ModeMutable)
	}
	if len(mutableNames) > 0 && name != pathselect.ModeArchive {
		return mode, fmt.Errorf("mutable_names needs mode = %q", pathselect.ModeArchive)
	}
	for _, pattern := range mutableNames {
		if err := validateNamePattern(pattern); err != nil {
			return mode, fmt.Errorf("mutable_names entry %q: %w", pattern, err)
		}
	}
	return mode, nil
}

func validateNamePattern(pattern string) error {
	name, ofFolder := strings.CutSuffix(pattern, "/")
	switch {
	case name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\n"):
		return errors.New(`write the name of a file, such as "*.xmp", or of one folder with "/" at its end, such as "previews/"`)
	case ofFolder && strings.HasPrefix(name, ".squirrel"):
		return errors.New(`squirrel keeps the folders that start with ".squirrel" for itself: leave the entry out`)
	}
	if _, err := path.Match(name, ""); err != nil {
		return fmt.Errorf(`%w: close each "[" with "]", and write "\" before a "[" or "*" that is part of the name`, err)
	}
	return nil
}
