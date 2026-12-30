package config

import (
	"slices"
	"strings"
	"testing"
)

// wantRefused loads a config and wants it refused with each of says.
func wantRefused(t *testing.T, body string, says ...string) {
	t.Helper()
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatalf("loaded:\n%s", body)
	}
	for _, want := range says {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to say %q", err, want)
		}
	}
}

const (
	removedKeyVolume = "[volumes.pics]\npath = \"/tmp/pics\"\n"
	removedKeyNode   = "[nodes.nas]\nendpoint = \"http://nas:8443\"\nauth = { bearer = \"t\" }\n"
	removedKeyPacked = "[destinations.box]\ntype = \"local\"\nroot = \"/d\"\nlayout = \"packed\"\n"
	removedKeySFTP   = "[destinations.box]\ntype = \"sftp\"\nhost = \"h\"\nuser = \"u\"\nroot = \"/d\"\nencrypted = true\nlayout = \"packed\"\n"
)

// removedCases are configs with one removed setting each, where it stands, and
// its row in removedSettings.
var removedCases = map[string]struct{ body, key, pattern string }{
	"hook section":   {removedKeyVolume + "[volumes.pics.hook]\ncommand = [\"true\"]\n", "volumes.pics.hook", "volumes.*.hook"},
	"empty hook":     {removedKeyVolume + "[volumes.pics.hook]\n", "volumes.pics.hook", "volumes.*.hook"},
	"inline hook":    {removedKeyVolume + "hook = { command = [\"true\"] }\n", "volumes.pics.hook", "volumes.*.hook"},
	"beside a typo":  {removedKeyVolume + "sync_evry = \"1h\"\n[volumes.pics.hook]\ncommand = [\"true\"]\n", "volumes.pics.hook", "volumes.*.hook"},
	"scan interval":  {"[agent]\nscan_interval = \"24h\"\n", "agent.scan_interval", "agent.scan_interval"},
	"scan strategy":  {"[agent]\nscan_strategy = \"deep\"\n", "agent.scan_strategy", "agent.scan_strategy"},
	"cloud":          {"[backups]\ncloud = false\n", "backups.cloud", "backups.cloud"},
	"enabled":        {"[backups]\nenabled = true\n", "backups.enabled", "backups.enabled"},
	"dedup strategy": {removedKeyNode + "dedup_strategy = \"copy\"\n", "nodes.nas.dedup_strategy", "nodes.*.dedup_strategy"},
	"pack threshold": {removedKeyPacked + "pack_threshold = \"32MiB\"\n", "destinations.box.pack_threshold", "destinations.*.pack_threshold"},
	"zstd level":     {removedKeyPacked + "zstd_level = 3\n", "destinations.box.zstd_level", "destinations.*.zstd_level"},
	"hash algo":      {removedKeySFTP + "hash_algo = \"sha256\"\n", "destinations.box.hash_algo", "destinations.*.hash_algo"},
}

// TestRemovedSettingsAreRefused: a setting an older version had is refused where
// it stands, also when it holds what is now fixed.
func TestRemovedSettingsAreRefused(t *testing.T) {
	for name, c := range removedCases {
		t.Run(name, func(t *testing.T) {
			wantRefused(t, c.body, c.key+": "+removedSettings[c.pattern])
		})
	}
}

func TestEveryRemovedSettingHasACase(t *testing.T) {
	var covered []string
	for _, c := range removedCases {
		covered = append(covered, c.pattern)
	}
	for pattern := range removedSettings {
		if !slices.Contains(covered, pattern) {
			t.Errorf("removedSettings[%q] has no case in removedCases", pattern)
		}
	}
}

// TestCryptIsRefusedBeforeARemovedSetting: a crypt block may hold the only copy
// of the passwords to the stored files, so no other edit is asked for first.
func TestCryptIsRefusedBeforeARemovedSetting(t *testing.T) {
	wantRefused(t, removedKeySFTP+"hash_algo = \"sha256\"\ncrypt = { password = \"p\" }\n",
		"destinations.box: crypt is refused")
}

func TestRemovedDestinationTypesAreRefused(t *testing.T) {
	for typ, instead := range removedTypes {
		t.Run(typ, func(t *testing.T) {
			body := "[destinations.repo]\ntype = \"" + typ + "\"\nroot = \"/tmp/repo\"\npassword = \"s3cret\"\n" +
				"[volumes.pics]\npath = \"/tmp/pics\"\nsync_to = [\"repo\"]\n"

			wantRefused(t, body, "destinations.repo: "+instead)
		})
	}
}
