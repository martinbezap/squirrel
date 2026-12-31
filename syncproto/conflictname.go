package syncproto

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// maxNameBytes is the longest file name the usual file systems take.
const maxNameBytes = 255

// ConflictName is the n-th name for a file called name that was edited on node
// while another version kept that name.
func ConflictName(name, node string, day time.Time, n int) string {
	stem, ext := splitName(name)
	label := fmt.Sprintf(" (edited on %s, %d %s", node, day.Day(), day.Month())
	if n > 1 {
		label += fmt.Sprintf(", %d", n)
	}
	label += ")"
	return cutAtRune(stem, maxNameBytes-len(label)-len(ext)) + label + ext
}

// splitName divides name at its last dot, unless that is its first character or
// what follows leaves no room for a label.
func splitName(name string) (stem, ext string) {
	ext = path.Ext(name)
	if len(ext) == len(name) || len(ext) > maxNameBytes/2 {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}

// Unlabelled is name without the label of a conflict.
func Unlabelled(name string) string {
	stem, ext := splitName(name)
	return conflictLabel.ReplaceAllString(stem, "") + ext
}

// cutAtRune is s without the characters which end after limit bytes.
func cutAtRune(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:max(limit, 0)]
}

var conflictLabel = regexp.MustCompile(` \(edited on ([A-Za-z0-9_-]+), \d{1,2} [A-Z][a-z]+(, \d+)?\)$`)

// IsConflictNameOf reports whether ConflictName gives candidate for name, on any
// node and day.
func IsConflictNameOf(candidate, name string) bool {
	return ConflictNameNode(candidate, name) != ""
}

// ConflictNameNode is the node in the label of candidate, where ConflictName
// gives candidate for name on that node and any day, and empty otherwise.
func ConflictNameNode(candidate, name string) string {
	stem, ext := splitName(name)
	labelled, hasExt := strings.CutSuffix(candidate, ext)
	label := conflictLabel.FindStringSubmatch(labelled)
	if !hasExt || label == nil || strings.TrimSuffix(labelled, label[0]) != cutAtRune(stem, maxNameBytes-len(label[0])-len(ext)) {
		return ""
	}
	return label[1]
}
