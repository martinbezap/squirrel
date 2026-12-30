package config

import (
	"strings"
	"testing"
)

// removedCases are configs with one removed setting each, and what the refusal
// says.
var removedCases = map[string]struct{ body, want string }{
	"cloud": {
		"[backups]\ncloud = false\n",
		"backups: cloud is gone",
	},
	"enabled": {
		"[backups]\nenabled = true\n",
		"backups: enabled is gone",
	},
	"dedup_strategy": {
		"[nodes.nas]\nendpoint = \"http://nas:8443\"\ndedup_strategy = \"copy\"\nauth = { bearer = \"t\" }\n",
		"nodes.nas: dedup_strategy is gone",
	},
	"pack_threshold": {
		"[destinations.box]\ntype = \"local\"\nroot = \"/d\"\nlayout = \"packed\"\npack_threshold = \"32MiB\"\n",
		"destinations.box: pack_threshold is gone",
	},
	"zstd_level": {
		"[destinations.box]\ntype = \"local\"\nroot = \"/d\"\nlayout = \"packed\"\nzstd_level = 3\n",
		"destinations.box: zstd_level is gone",
	},
	"hash_algo": {
		"[destinations.box]\ntype = \"sftp\"\nhost = \"h\"\nuser = \"u\"\nroot = \"/d\"\nencrypted = true\nlayout = \"packed\"\nhash_algo = \"sha256\"\n",
		"destinations.box: hash_algo is gone",
	},
}

// TestLoadRefusesSettingsOfAnOlderVersion: a setting an older version had is refused by
// name, also when it holds what is now fixed.
func TestLoadRefusesSettingsOfAnOlderVersion(t *testing.T) {
	for name, c := range removedCases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, c.body))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to say %q", err, c.want)
			}
		})
	}
}

// TestEveryRemovedSettingHasACase: every row of the table has a case.
func TestEveryRemovedSettingHasACase(t *testing.T) {
	for setting := range removedSettings {
		key := setting[strings.LastIndex(setting, ".")+1:]
		if _, ok := removedCases[key]; !ok {
			t.Errorf("removedSettings[%q] has no case in removedCases", setting)
		}
	}
}
