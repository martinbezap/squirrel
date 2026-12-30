package config

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/mbertschler/squirrel/keys"
)

// placeKeyFile tells each volume and each encrypted destination where the key
// file lies.
func (c *Config) placeKeyFile() error {
	path, err := filepath.Abs(keys.Path(c.Path))
	if err != nil {
		return fmt.Errorf("locate the key file: %w", err)
	}
	for _, v := range c.Volumes {
		v.KeyFile = path
	}
	for _, d := range c.Destinations {
		if d.Encrypted() {
			d.KeyFile = path
		}
	}
	return nil
}

// HoldsKeyFile reports whether the key file holds a key and lies in v, so
// that a push of v would copy it.
func (v *Volume) HoldsKeyFile() bool {
	alone := Config{Volumes: map[string]*Volume{v.Name: v}}
	return v.KeyFileContent() != nil && alone.VolumeHolding(v.KeyFile) != nil
}

// KeyFileContent is what the key file holds when that includes the start of a
// secret key, in one-byte text or in UTF-16, else nil.
func (v *Volume) KeyFileContent() []byte {
	content, err := os.ReadFile(v.KeyFile)
	if err != nil || !bytes.Contains(bytes.ReplaceAll(content, []byte{0}, nil), []byte("AGE-SECRET-KEY-")) {
		return nil
	}
	return content
}

// VolumeHolding returns the volume that the file or folder at path lies in, or
// nil. Symlinks are resolved first, and folders are compared as files on disk,
// so another spelling of a volume's root counts too. Neither path nor its
// folders need to exist. Of nested volumes it returns the innermost, and of two
// with one root the first by name.
func (c *Config) VolumeHolding(path string) *Volume {
	names := slices.Sorted(maps.Keys(c.Volumes))
	for dir := resolveExisting(path); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			for _, name := range names {
				root, err := os.Stat(c.Volumes[name].Path)
				if err == nil && os.SameFile(info, root) {
					return c.Volumes[name]
				}
			}
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// resolveExisting makes path absolute and follows the symlinks of as much of it
// as exists.
func resolveExisting(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	rest := ""
	for dir := abs; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if target, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(target, rest)
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
	return abs
}
