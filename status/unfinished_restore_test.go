package status

import (
	"strings"
	"testing"
)

func TestAnUnfinishedRestoreIsAmber(t *testing.T) {
	v := VolumeStatus{Name: "pics", Index: Index{State: IndexComplete}}
	finished := v.Level()

	v.UnfinishedRestore = "nas"

	if got := v.Level(); finished == LevelWarn || got != LevelWarn {
		t.Errorf("level = %v, was %v; want amber", got, finished)
	}
	if line := UnfinishedRestoreLabel(v); !strings.Contains(line, "`squirrel restore pics --from nas --in-place`") {
		t.Errorf("label = %q, want the command that finishes the restore", line)
	}
}
