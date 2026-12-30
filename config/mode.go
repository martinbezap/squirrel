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
	if pattern == "" || strings.ContainsAny(pattern, "/\n") {
		return errors.New("it has to be a pattern for a file name, without a folder")
	}
	_, err := path.Match(pattern, "")
	return err
}
