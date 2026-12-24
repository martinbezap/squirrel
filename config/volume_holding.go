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

func (c *Config) refuseKeyInVolume() error {
	path := keys.Path(c.Path)
	v := c.VolumeHolding(path)
	if v == nil || !holdsKeyText(path) {
		return nil
	}
	return fmt.Errorf("the key file %s lies in volume %q, which would copy it to its destinations: "+
		"move the config and the key file out of every volume and name the config with --config or SQUIRREL_CONFIG, "+
		"and if the key file is a link, move the file it points to. "+
		"If the volume was synced while the key file lay in it, delete the copy at its destinations and make a new key with `squirrel key new`",
		path, v.Name)
}

// holdsKeyText reports whether the file at path holds the start of a secret
// key, in one-byte text or in UTF-16.
func holdsKeyText(path string) bool {
	content, err := os.ReadFile(path)
	return err == nil && bytes.Contains(bytes.ReplaceAll(content, []byte{0}, nil), []byte("AGE-SECRET-KEY-"))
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
