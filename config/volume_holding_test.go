package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVolumeHolding(t *testing.T) {
	dir := t.TempDir()
	mkdir := func(path string) string {
		t.Helper()
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(full, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		return full
	}
	link := func(target, name string) string {
		t.Helper()
		full := filepath.Join(dir, name)
		if err := os.Symlink(target, full); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		return full
	}
	photos := mkdir("photos")
	mkdir("photos2")
	mkdir("photos/below/settings")
	mkdir("photos/nested")
	disk := mkdir("disk/music")
	outside := mkdir("outside")

	c := &Config{Volumes: map[string]*Volume{
		"photos":    {Name: "photos", Path: photos},
		"nested":    {Name: "nested", Path: filepath.Join(photos, "nested")},
		"music":     {Name: "music", Path: link(disk, "music")},
		"unplugged": {Name: "unplugged", Path: filepath.Join(dir, "unplugged")},
	}}

	for name, tc := range map[string]struct{ path, want string }{
		"the root itself":                 {photos, "photos"},
		"a folder below":                  {filepath.Join(photos, "below", "settings"), "photos"},
		"a key file that does not exist":  {filepath.Join(photos, "below", "key.txt"), "photos"},
		"folders that do not exist":       {filepath.Join(photos, "new", "deeper", "key.txt"), "photos"},
		"the innermost of nested volumes": {filepath.Join(photos, "nested", "key.txt"), "nested"},
		"a sibling with the same prefix":  {filepath.Join(dir, "photos2", "key.txt"), ""},
		"outside":                         {filepath.Join(outside, "key.txt"), ""},
		"a symlinked config folder": {
			filepath.Join(link(filepath.Join(photos, "below", "settings"), "settings"), "key.txt"), "photos"},
		"a symlink that leaves the volume": {
			filepath.Join(link(outside, "photos/away"), "key.txt"), ""},
		"a symlinked volume, by its target": {filepath.Join(disk, "key.txt"), "music"},
		"a symlinked volume, by its link":   {filepath.Join(dir, "music", "key.txt"), "music"},
		"a volume that does not exist":      {filepath.Join(dir, "unplugged", "key.txt"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := ""
			if v := c.VolumeHolding(tc.path); v != nil {
				got = v.Name
			}
			if got != tc.want {
				t.Errorf("VolumeHolding(%s) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestVolumeHoldingARelativePath(t *testing.T) {
	photos := t.TempDir()
	t.Chdir(photos)
	c := &Config{Volumes: map[string]*Volume{"photos": {Name: "photos", Path: photos}}}
	if c.VolumeHolding("key.txt") == nil {
		t.Errorf("a relative path below the volume lies in none")
	}
}

func TestVolumeHoldingIgnoresCaseWhereTheFileSystemDoes(t *testing.T) {
	photos := filepath.Join(t.TempDir(), "photos")
	if err := os.Mkdir(photos, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	shouted := filepath.Join(filepath.Dir(photos), "PHOTOS")
	if _, err := os.Stat(shouted); err != nil {
		t.Skip("this file system tells upper and lower case apart")
	}
	c := &Config{Volumes: map[string]*Volume{"photos": {Name: "photos", Path: photos}}}
	if c.VolumeHolding(filepath.Join(shouted, "key.txt")) == nil {
		t.Errorf("another spelling of the volume's root lies in none")
	}
}
