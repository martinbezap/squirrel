package config

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/mbertschler/squirrel/pathselect"
)

// resolveIgnoredNames is the ignored_names list, or the default of this
// operating system where the key is absent: a Mac writes .DS_Store into each
// folder it shows.
func resolveIgnoredNames(names *[]string) (pathselect.Names, error) {
	if names == nil {
		if runtime.GOOS == "darwin" {
			return pathselect.Names{".DS_Store"}, nil
		}
		return nil, nil
	}
	for _, name := range *names {
		switch {
		case name == "" || name == "." || name == ".." || strings.Contains(name, "/"):
			return nil, fmt.Errorf("ignored_names entry %q is not a file name", name)
		case strings.HasPrefix(name, ".squirrel"):
			return nil, fmt.Errorf("ignored_names entry %q is one of squirrel's own names", name)
		}
	}
	return pathselect.Names(*names), nil
}
