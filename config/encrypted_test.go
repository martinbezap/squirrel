package config

import (
	"strings"
	"testing"
)

const (
	encryptedSFTP   = "type = \"sftp\"\nhost = \"h\"\nuser = \"u\"\nroot = \"/data\"\n"
	encryptedLocal  = "type = \"local\"\nroot = \"/mnt/usb\"\n"
	encryptedKopia  = "type = \"kopia\"\nroot = \"/repo\"\npassword = \"pw\"\n"
	encryptedFormat = "format = \"encrypted\"\n"
	mirrorFormat    = "format = \"mirror\"\n"
)

func loadOneDestination(t *testing.T, body string) (*Config, error) {
	t.Helper()
	return Load(writeConfig(t, "[destinations.d]\n"+body))
}

// TestLoadRefusesRemovedSettings: the cloud types and the settings squirrel
// does not have fail the load, so no destination is written with a setting
// silently ignored.
func TestLoadRefusesRemovedSettings(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"s3":                {"type = \"s3\"\nbucket = \"b\"\nroot = \"/\"\n", "cloud transport"},
		"b2":                {"type = \"b2\"\nbucket = \"b\"\nroot = \"/\"\n", "cloud transport"},
		"gcs":               {"type = \"gcs\"\nbucket = \"b\"\nroot = \"/\"\n", "cloud transport"},
		"content-addressed": {encryptedLocal + "layout = \"content-addressed\"\n", "see the upgrading guide"},
		"checkers":          {encryptedLocal + mirrorFormat + "checkers = 4\n", `unknown field "checkers"`},
		"force_path_style":  {encryptedLocal + mirrorFormat + "force_path_style = true\n", `unknown field "force_path_style"`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadOneDestination(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to say %q", err, tc.want)
			}
		})
	}
}

// TestLoadRefusesCryptBeforeAnythingElse: whatever else is wrong with a
// destination that has a crypt block, the refusal says to keep its passwords.
func TestLoadRefusesCryptBeforeAnythingElse(t *testing.T) {
	const block = "\n[destinations.d.crypt]\npassword = \"pw\"\n"
	for name, body := range map[string]string{
		"sftp without a format":  encryptedSFTP,
		"sftp with a mirror":     encryptedSFTP + mirrorFormat,
		"sftp asking to encrypt": encryptedSFTP + encryptedFormat,
		"local":                  encryptedLocal,
		"kopia":                  encryptedKopia,
		"s3":                     "type = \"s3\"\nbucket = \"b\"\nroot = \"/\"\n",
		"content-addressed":      encryptedSFTP + "layout = \"content-addressed\"\n",
		"no type":                "root = \"/data\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadOneDestination(t, body+block)
			if err == nil {
				t.Fatal("Load accepted it")
			}
			for _, want := range []string{"no longer exists", "save its passwords", "open only with them", "readable"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want it to say %q", err, want)
				}
			}
		})
	}
}
