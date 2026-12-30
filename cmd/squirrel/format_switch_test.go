package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// TestADestinationSwitchedToTheOtherFormatFreesNothing: a root that one format
// wrote and verified, declared as the other, takes no sync. Once a sync was
// refused, offload frees no file on what the index records, with or without
// --dangerously-trust-last-sync, and the root stays as it is.
func TestADestinationSwitchedToTheOtherFormatFreesNothing(t *testing.T) {
	for kind, on := range map[string]vaultOn{"local": localVault, "sftp": sftpVault} {
		for from, to := range map[string]string{"mirror": "encrypted", "encrypted": "mirror"} {
			t.Run(kind+"/"+from+" to "+to, func(t *testing.T) {
				isolateConfig(t)
				root := t.TempDir()
				pics, box := filepath.Join(root, "pics"), filepath.Join(root, "box")
				for _, dir := range []string{pics, box} {
					if err := os.Mkdir(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				writeTestFile(t, filepath.Join(pics, "a.txt"), "alpha")
				writeTestFile(t, filepath.Join(pics, "b.txt"), "bravo")
				destination := on(t, box)
				config := writeCheckConfig(t, "")
				declare := func(format string) {
					body := fmt.Sprintf("node_name = \"thisnode\"\ndb = %q\n[destinations.box]\n%sformat = %q\n"+
						"[volumes.pics]\npath = %q\nsync_to = [\"box\"]\noffload_requires = [\"box\"]\noffload_min_age = \"0s\"\n",
						filepath.Join(root, "index.db"), destination, format, pics)
					if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
					if format == "encrypted" {
						giveCheckedTestKey(t, config)
					}
				}
				declare(from)
				runCLI(t, "--config", config, "index", "pics")
				runCLI(t, "--config", config, "sync", "pics", "--init")
				runCLI(t, "--config", config, "verify", "box")
				wantContains(t, runCLI(t, "--config", config, "offload", "pics", ".", "--dry-run"), "offloaded=2 not_durable=0")

				declare(to)
				wantContains(t, runCLI(t, "--config", config, "offload", "pics", ".", "--dry-run"), "offloaded=0 not_durable=2")
				stored := readTree(t, box)
				for _, args := range [][]string{{"sync", "pics"}, {"sync", "pics", "--init"}} {
					out, err := runCLIExpectErr(t, append([]string{"--config", config}, args...)...)
					wantContains(t, out+err.Error(), "refused")
				}

				for _, trust := range []string{"--dangerously-trust-last-sync=false", "--dangerously-trust-last-sync"} {
					wantContains(t, runCLI(t, "--config", config, "offload", "pics", ".", trust), "offloaded=0 not_durable=2")
				}
				for _, name := range []string{"a.txt", "b.txt"} {
					if _, err := os.Stat(filepath.Join(pics, name)); err != nil {
						t.Errorf("the file on disk: %v", err)
					}
				}
				if got := readTree(t, box); !maps.Equal(got, stored) {
					t.Errorf("the root changed: %d entries, want %d", len(got), len(stored))
				}
			})
		}
	}
}
