package pathselect

import (
	"path"
	"slices"
)

// Names are file names which a machine leaves alone, in any folder.
type Names []string

// Has reports whether the file at the slash-separated path rel has one of the
// names.
func (n Names) Has(rel string) bool { return slices.Contains(n, path.Base(rel)) }
