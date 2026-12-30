package index

import (
	"strings"
	"testing"
)

// TestALossWarningPromisesNothingForAnOldVersion: no sync brings back a file of
// .squirrel-history.
func TestALossWarningPromisesNothingForAnOldVersion(t *testing.T) {
	got := Report{Lost: []string{".squirrel-history/run-1/a.txt"}}.LossWarning("docs")
	if want := "an old version in .squirrel-history does not"; !strings.Contains(got, want) {
		t.Errorf("warning = %q, want %q in it", got, want)
	}
}
