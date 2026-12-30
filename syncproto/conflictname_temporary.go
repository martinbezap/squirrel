package syncproto

import (
	"path"
	"regexp"
	"strings"
)

var conflictLabel = regexp.MustCompile(` \(edited on [A-Za-z0-9_-]+, \d{1,2} [A-Z][a-z]+(, \d+)?\)$`)

// splitName divides name at its last dot, unless that is its first character or
// what follows leaves no room for a label.
func splitName(name string) (stem, ext string) {
	ext = path.Ext(name)
	if len(ext) == len(name) || len(ext) > 127 {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}
