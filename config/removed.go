package config

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// removedSettings maps each setting an older version had to the sentence that
// refuses it. A "*" stands for the name of a destination or node.
var removedSettings = map[string]string{
	"backups.cloud":                 "cloud is gone: every destination gets a copy of the index, so delete the line",
	"backups.enabled":               "enabled is gone: a copy of the index is taken after every sync, so delete the line",
	"nodes.*.dedup_strategy":        "dedup_strategy is gone: a node always copies a file it already has under another name, so delete the line",
	"destinations.*.pack_threshold": "pack_threshold is gone: files under 4 MiB are always packed, so delete the line",
	"destinations.*.zstd_level":     "zstd_level is gone: packs are always compressed at level 3, so delete the line",
	"destinations.*.hash_algo":      "hash_algo is gone: an sftp server checks encrypted files with sha256sum, so delete the line",
}

// refuseRemovedDestinationKeys stops at the first removed setting of a
// destination's table, by name.
func refuseRemovedDestinationKeys(table map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if sentence, ok := removedSettings["destinations.*."+key]; ok {
			return errors.New(sentence)
		}
	}
	return nil
}

// removedSetting is the refusal of the first removed setting among the keys the
// decoder found no field for, or nil.
func removedSetting(unknown []toml.DecodeError) error {
	for _, e := range unknown {
		key := e.Key()
		if len(key) < 2 {
			continue
		}
		name := slices.Clone([]string(key))
		if len(name) == 3 {
			name[1] = "*"
		}
		if sentence, ok := removedSettings[strings.Join(name, ".")]; ok {
			return errors.New(strings.Join(key[:len(key)-1], ".") + ": " + sentence)
		}
	}
	return nil
}
