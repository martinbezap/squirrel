package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const keyText = "# squirrel key file\nAGE-SECRET-KEY-PQ-1EXAMPLE\n"

func wantKeyRefusal(t *testing.T, configPath string) {
	t.Helper()
	_, err := Load(configPath)
	if err == nil {
		t.Fatalf("Load succeeded with the key file in a volume")
	}
	for _, want := range []string{`lies in volume "home"`, "--config or SQUIRREL_CONFIG",
		"move the file it points to", "delete the copy at its destinations", "`squirrel key new`"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "AGE-SECRET-KEY") {
		t.Errorf("key text in: %v", err)
	}
}

func volumeAt(path string) string {
	return "[volumes.home]\npath = " + strconv.Quote(path) + "\n"
}

func writeKeyText(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestLoadRefusesAKeyFileInAVolume(t *testing.T) {
	utf16 := "\xff\xfe"
	for _, c := range keyText {
		utf16 += string([]byte{byte(c), 0})
	}
	for name, content := range map[string]string{
		"a key file":       keyText,
		"a damaged one":    "AGE-SECRET-KEY-PQ-1",
		"a UTF-16 one":     utf16,
		"a quoted one":     `"AGE-SECRET-KEY-PQ-1EXAMPLE"`,
		"a key in comment": "# AGE-SECRET-KEY-PQ-1EXAMPLE\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := writeConfig(t, "")
			writeKeyText(t, p, volumeAt(filepath.Dir(p)))
			writeKeyText(t, filepath.Join(filepath.Dir(p), "key.txt"), content)
			wantKeyRefusal(t, p)
		})
	}
}

// The key usually exists before the volume that holds it is declared.
func TestLoadRefusesAVolumeAddedAroundAKeyFile(t *testing.T) {
	p := writeConfig(t, "")
	writeKeyText(t, filepath.Join(filepath.Dir(p), "key.txt"), keyText)
	if _, err := Load(p); err != nil {
		t.Fatalf("Load without a volume: %v", err)
	}
	writeKeyText(t, p, volumeAt(filepath.Dir(p)))
	wantKeyRefusal(t, p)
}

func TestLoadRefusesAKeyFileLinkedIntoAVolume(t *testing.T) {
	volume := t.TempDir()
	p := writeConfig(t, volumeAt(volume))
	writeKeyText(t, filepath.Join(volume, "key.txt"), keyText)
	if err := os.Symlink(filepath.Join(volume, "key.txt"), filepath.Join(filepath.Dir(p), "key.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	wantKeyRefusal(t, p)
}

func TestLoadTakesAVolumeWithoutASecretKey(t *testing.T) {
	for name, content := range map[string]string{
		"no key file":          "",
		"an unrelated key.txt": "the key is under the mat\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := writeConfig(t, "")
			writeKeyText(t, p, volumeAt(filepath.Dir(p)))
			if content != "" {
				writeKeyText(t, filepath.Join(filepath.Dir(p), "key.txt"), content)
			}
			if _, err := Load(p); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

func TestLoadTakesAKeyFileOutsideEveryVolume(t *testing.T) {
	p := writeConfig(t, volumeAt(t.TempDir()))
	writeKeyText(t, filepath.Join(filepath.Dir(p), "key.txt"), keyText)
	if _, err := Load(p); err != nil {
		t.Fatalf("Load: %v", err)
	}
}
