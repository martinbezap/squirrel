package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// plainSync is a volume named name with one file called file, and a local
// destination of the given format with its root already in place.
func plainSync(t *testing.T, format, name, file string) (config, root string) {
	t.Helper()
	dir := t.TempDir()
	volume, root := filepath.Join(dir, "folder"), filepath.Join(dir, "root")
	for _, d := range []string{volume, root} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(volume, file), "alpha")
	config = writeCheckConfig(t, fmt.Sprintf("db = %q\n[destinations.usb]\ntype = \"local\"\nroot = %q\nformat = %q\n"+
		"[volumes.%s]\npath = %q\nsync_to = [\"usb\"]\n",
		filepath.Join(dir, "index.db"), root, format, name, volume))
	runCLI(t, "--config", config, "index", name)
	return config, root
}

// TestPackedFilesInTheClearAreRefused: a root that holds packs or objects which
// aren't encrypted takes no sync under either format, and stays as it is.
func TestPackedFilesInTheClearAreRefused(t *testing.T) {
	const stored = "0fbd9d850077b21adb5b83331bfadf6d23d489013cb539dcf0fc32170f0990e4"
	for _, format := range []string{"mirror", "encrypted"} {
		for _, dir := range []string{"packs", "objects"} {
			t.Run(format+" over "+dir, func(t *testing.T) {
				config, root := plainSync(t, format, "docs", "a.txt")
				if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(root, dir, stored), "packed in the clear")
				before := readTree(t, root)

				out, err := runCLIExpectErr(t, "--config", config, "sync", "--init")

				if err == nil || !strings.Contains(out, "holds packed files that aren't encrypted") ||
					!strings.Contains(out, "bring back what you offloaded there with the older squirrel") {
					t.Errorf("sync: %v\n%s", err, out)
				}
				if after := readTree(t, root); !maps.Equal(after, before) {
					t.Errorf("the refused sync changed the root: %v, want %v", after, before)
				}
			})
		}
	}
}

// TestAMirrorOfAFolderNamedPacksSyncsAgain: the folder a mirror keeps for a
// volume carries its marker, which tells it from stored packs.
func TestAMirrorOfAFolderNamedPacksSyncsAgain(t *testing.T) {
	config, _ := plainSync(t, "mirror", "packs", "map-1")

	runCLI(t, "--config", config, "sync", "--init")
	wantContains(t, runCLI(t, "--config", config, "sync"), "status=success")
}
