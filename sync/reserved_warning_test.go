package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
)

// TestTheHistoryOfASyncDrawsNoWarning: a version which a sync replaced and kept
// lies in the folder of its run, and anything else in there still warns.
func TestTheHistoryOfASyncDrawsNoWarning(t *testing.T) {
	root := t.TempDir()
	vol := &config.Volume{Name: "pics", Path: root}
	writeVolumeFile(t, root, HistoryDirName+"/run-4/plan.txt", "an old plan")
	if got := historyDirInSourceWarning(vol); got != "" {
		t.Errorf("warning = %q, want none", got)
	}
	writeVolumeFile(t, root, HistoryDirName+"/mine.txt", "put here by hand")
	if got := historyDirInSourceWarning(vol); !strings.Contains(got, HistoryDirName) {
		t.Errorf("warning = %q, want one", got)
	}
}

// TestStagingWarningLeavesOutWhatIsBeingReceived pins that a staging directory
// holding only the agent's incoming folders draws no advice to move it, and that
// anything else in it still does.
func TestStagingWarningLeavesOutWhatIsBeingReceived(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		dirs  []string
		warns bool
	}{
		{name: "empty"},
		{name: "one receive", files: []string{"incoming-7/.squirrel-incoming-1"}},
		{name: "two receives", dirs: []string{"incoming-7", "incoming-12"}},
		{name: "a file beside a receive", dirs: []string{"incoming-7"}, files: []string{"notes.txt"}, warns: true},
		{name: "a folder of another name", dirs: []string{"incoming-mine"}, warns: true},
		{name: "a signed number", dirs: []string{"incoming-+7"}, warns: true},
		{name: "a file named like a receive", files: []string{"incoming-3"}, warns: true},
		{name: "a destination's staging", dirs: []string{"run-4"}, warns: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			staging := filepath.Join(root, StagingDirName)
			for _, dir := range append([]string{""}, tc.dirs...) {
				if err := os.MkdirAll(filepath.Join(staging, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range tc.files {
				abs := filepath.Join(staging, file)
				if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(abs, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			got := historyDirInSourceWarning(&config.Volume{Name: "pics", Path: root})

			if warns := strings.Contains(got, StagingDirName); warns != tc.warns {
				t.Errorf("warning = %q, want one: %v", got, tc.warns)
			}
		})
	}
}
