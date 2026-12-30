package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// removedSettings says what to write instead of each setting or section
// squirrel dropped. A key is its dotted path, with * for a name of your own.
var removedSettings = map[string]string{
	"agent.scan_interval":           "set full_index_every in [agent] to read every file on a schedule, or index_every on a folder to look for changes by size and time",
	"agent.scan_strategy":           "delete the line: full_index_every in [agent] reads every file, and the agent's other indexing goes by size and time",
	"backups.cloud":                 "delete the line: every destination gets a copy of the index",
	"backups.enabled":               "delete the line: a copy of the index is taken after every sync",
	"destinations.*.hash_algo":      "delete the line: an sftp server checks encrypted files with sha256sum",
	"destinations.*.pack_threshold": "delete the line: files under 4 MiB are always packed",
	"destinations.*.zstd_level":     "delete the line: packs are always compressed at level 3",
	"nodes.*.dedup_strategy":        "delete the line: a node always copies a file it already has under another name",
	"volumes.*.hook":                "squirrel runs no hooks, so delete this section and start that command from a timer of your own",
}

// removedTypes says what to do instead of each destination type squirrel
// dropped.
var removedTypes = map[string]string{
	"kopia": `squirrel no longer runs kopia: take this destination out, also from sync_to and offload_requires, and run kopia on the repository from a timer of your own, with the same password`,
}

// refuseRemoved is the refusal for the first removed setting among the keys a
// strict decode found no field for, or nil when there is none.
func refuseRemoved(err error) error {
	strict, ok := errors.AsType[*toml.StrictMissingError](err)
	if !ok {
		return nil
	}
	for _, missing := range strict.Errors {
		key := missing.Key()
		for pattern, instead := range removedSettings {
			if length, found := matchKey(pattern, key); found {
				return fmt.Errorf("%s: %s", strings.Join(key[:length], "."), instead)
			}
		}
	}
	return nil
}

// refuseRemovedDestinationKeys is the refusal for the first removed setting, by
// name, in the table of the destination name, or nil. A table with a crypt block
// is left to the refusal of that block.
func refuseRemovedDestinationKeys(name string, table map[string]any) error {
	if _, ok := table["crypt"]; ok {
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if instead, ok := removedSettings["destinations.*."+key]; ok {
			return fmt.Errorf("destinations.%s.%s: %s", name, key, instead)
		}
	}
	return nil
}

// matchKey reports whether key starts with the dotted pattern, and how many of
// its parts the pattern covers.
func matchKey(pattern string, key toml.Key) (int, bool) {
	parts := strings.Split(pattern, ".")
	if len(key) < len(parts) {
		return 0, false
	}
	for i, part := range parts {
		if part != "*" && part != key[i] {
			return 0, false
		}
	}
	return len(parts), true
}
