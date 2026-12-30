package main

import (
	"fmt"
	"maps"
	"path/filepath"
	"testing"
)

// TestAPackedDestinationInTheClearFreesNothingUnderAFormat: the index and the
// root in testdata/clear-packs were written with `layout = "packed"` and no
// encryption, synced and verified. Declared under either format, the root takes
// no sync, offload frees no file on what the index records, and the root stays
// as it is.
func TestAPackedDestinationInTheClearFreesNothingUnderAFormat(t *testing.T) {
	for _, format := range []string{"mirror", "encrypted"} {
		t.Run(format, func(t *testing.T) {
			root := loadFixture(t, "testdata/clear-packs", beforeFormatRoot, []string{"pics"}, "pics", "box")
			config := writeCheckConfig(t, fmt.Sprintf("node_name = \"thisnode\"\ndb = %q\n"+
				"[destinations.box]\ntype = \"local\"\nroot = %q\nformat = %q\n"+
				"[volumes.pics]\npath = %q\nsync_to = [\"box\"]\noffload_requires = [\"box\"]\noffload_min_age = \"0s\"\n",
				filepath.Join(root, "index.db"), filepath.Join(root, "box"), format, filepath.Join(root, "pics")))
			if format == "encrypted" {
				giveCheckedTestKey(t, config)
			}
			box := filepath.Join(root, "box")
			stored, files := readTree(t, box), readTree(t, filepath.Join(root, "pics"))

			wantContains(t, runCLI(t, "--config", config, "offload", "pics", "."), "offloaded=0 not_durable=3")
			for _, sync := range [][]string{{"sync"}, {"sync", "--init"}} {
				out, _ := runCLIExpectErr(t, append([]string{"--config", config}, sync...)...)
				wantContains(t, out, "status=refused")
			}

			for _, trust := range []string{"--dangerously-trust-last-sync=false", "--dangerously-trust-last-sync"} {
				wantContains(t, runCLI(t, "--config", config, "offload", "pics", ".", trust), "offloaded=0 not_durable=3")
			}
			if got := readTree(t, filepath.Join(root, "pics")); !maps.Equal(got, files) {
				t.Errorf("the volume holds %d files, want %d", len(got), len(files))
			}
			if got := readTree(t, box); !maps.Equal(got, stored) {
				t.Errorf("the old root changed: %d entries, want %d", len(got), len(stored))
			}
		})
	}
}
