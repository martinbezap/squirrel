package config

import (
	"strings"
	"testing"
)

// TestRefusedOlderSettingsNameTheUpgradingGuide: every setting the upgrading
// guide says to change leads there from the error it raises.
func TestRefusedOlderSettingsNameTheUpgradingGuide(t *testing.T) {
	const (
		guide      = "see the upgrading guide"
		olderGuide = "for a config from an older version, see the upgrading guide"
		sftp       = "[destinations.d]\n" + encryptedSFTP
		offloading = "[volumes.v]\npath = \"/v\"\nsync_to = [\"d\"]\noffload_requires = [\"d\"]\n"
	)
	for name, tc := range map[string]struct{ body, want string }{
		"sftp without encrypted":          {sftp, olderGuide},
		"hash_algo on a mirror":           {sftp + "encrypted = false\nhash_algo = \"sha256\"\n", olderGuide},
		"crypt":                           {sftp + "[destinations.d.crypt]\npassword = \"fake\"\n", guide},
		"s3":                              {"[destinations.d]\ntype = \"s3\"\nroot = \"bucket\"\n", olderGuide},
		"b2":                              {"[destinations.d]\ntype = \"b2\"\nroot = \"bucket\"\n", olderGuide},
		"gcs":                             {"[destinations.d]\ntype = \"gcs\"\nroot = \"bucket\"\n", olderGuide},
		"content-addressed":               {sftp + "encrypted = false\nlayout = \"content-addressed\"\n", guide},
		"path on a node":                  {"[nodes.n]\nendpoint = \"https://host:1\"\npath = \"/mnt\"\n", olderGuide},
		"kopia in offload_requires":       {"[destinations.d]\n" + encryptedKopia + offloading, olderGuide},
		"sftp mirror in offload_requires": {sftp + "encrypted = false\n" + offloading, olderGuide},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error that says %q, got %v", tc.want, err)
			}
		})
	}
}
