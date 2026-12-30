package config

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestIgnoredNames(t *testing.T) {
	load := func(t *testing.T, line string) (*Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(line+"\n[volumes.pics]\npath = \"/pics\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	var byDefault []string
	if runtime.GOOS == "darwin" {
		byDefault = []string{".DS_Store"}
	}
	for line, want := range map[string][]string{
		"":                   byDefault,
		"ignored_names = []": {},
		`ignored_names = ["Thumbs.db", ".DS_Store"]`: {"Thumbs.db", ".DS_Store"},
	} {
		cfg, err := load(t, line)
		if err != nil || !slices.Equal(cfg.IgnoredNames, want) || !slices.Equal(cfg.Volumes["pics"].Ignored, want) {
			t.Errorf("%q: %v, want %q on the config and each volume", line, err, want)
		}
	}
	for _, name := range []string{"", ".", "..", "a/b", ".squirrel-volume", ".squirrel-history"} {
		if _, err := load(t, `ignored_names = ["`+name+`"]`); err == nil {
			t.Errorf("name %q was accepted", name)
		}
	}
}
