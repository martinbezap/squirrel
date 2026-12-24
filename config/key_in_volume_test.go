package config

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

const keyText = "# squirrel key file\nAGE-SECRET-KEY-PQ-1EXAMPLE\n"

func volumeAt(path string) string {
	return "[volumes.home]\npath = " + strconv.Quote(path) + "\n"
}

func writeKeyText(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func loadHome(t *testing.T, path string) *Volume {
	t.Helper()
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg.Volumes["home"]
}

// A volume around the config holds the key file once the file holds anything
// that starts like a secret key.
func TestVolumeHoldsKeyFile(t *testing.T) {
	utf16 := "\xff\xfe"
	for _, c := range keyText {
		utf16 += string([]byte{byte(c), 0})
	}
	for name, tc := range map[string]struct {
		content string
		holds   bool
	}{
		"a key file":           {keyText, true},
		"a damaged one":        {"AGE-SECRET-KEY-PQ-1", true},
		"a UTF-16 one":         {utf16, true},
		"a quoted one":         {`"AGE-SECRET-KEY-PQ-1EXAMPLE"`, true},
		"a key in a comment":   {"# AGE-SECRET-KEY-PQ-1EXAMPLE\n", true},
		"an unrelated key.txt": {"the key is under the mat\n", false},
		"no key file":          {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			p := writeConfig(t, "")
			writeKeyText(t, p, volumeAt(filepath.Dir(p)))
			if tc.content != "" {
				writeKeyText(t, filepath.Join(filepath.Dir(p), "key.txt"), tc.content)
			}
			if got := loadHome(t, p).HoldsKeyFile(); got != tc.holds {
				t.Fatalf("HoldsKeyFile = %v, want %v", got, tc.holds)
			}
		})
	}
}

// What counts is where the key lies once links are followed.
func TestVolumeHoldsAKeyFileLinkedIntoIt(t *testing.T) {
	volume := t.TempDir()
	p := writeConfig(t, volumeAt(volume))
	writeKeyText(t, filepath.Join(volume, "key.txt"), keyText)
	if loadHome(t, p).HoldsKeyFile() {
		t.Fatal("a volume beside the config holds no key file")
	}
	if err := os.Symlink(filepath.Join(volume, "key.txt"), filepath.Join(filepath.Dir(p), "key.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if !loadHome(t, p).HoldsKeyFile() {
		t.Fatal("the link leads into the volume")
	}
}
