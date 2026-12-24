package config

import (
	"strings"
	"testing"
)

const (
	encryptedSFTP  = "type = \"sftp\"\nhost = \"h\"\nuser = \"u\"\nroot = \"/data\"\n"
	encryptedLocal = "type = \"local\"\nroot = \"/mnt/usb\"\n"
	encryptedKopia = "type = \"kopia\"\nroot = \"/repo\"\npassword = \"pw\"\n"
	packedLayout   = "layout = \"packed\"\n"
)

func loadOneDestination(t *testing.T, body string) (*Config, error) {
	t.Helper()
	return Load(writeConfig(t, "[destinations.d]\n"+body))
}

// TestLoadEncryptedFalse: an sftp destination states `encrypted`, a local one
// may, and false loads on both layouts.
func TestLoadEncryptedFalse(t *testing.T) {
	for name, body := range map[string]string{
		"sftp mirror":       encryptedSFTP + "encrypted = false\n",
		"sftp packed":       encryptedSFTP + packedLayout + "encrypted = false\n",
		"local left out":    encryptedLocal,
		"local false":       encryptedLocal + "encrypted = false\n",
		"kopia without key": encryptedKopia,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadOneDestination(t, body); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

// TestLoadRefusesEncrypted: the key is required on sftp on every layout and
// refused on kopia, and true is refused everywhere while squirrel cannot
// encrypt, naming a layout that cannot be encrypted at all.
func TestLoadRefusesEncrypted(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"sftp mirror without the key": {encryptedSFTP, []string{"encrypted is required"}},
		"sftp packed without the key": {encryptedSFTP + packedLayout, []string{"encrypted is required"}},
		"kopia":                       {encryptedKopia + "encrypted = false\n", []string{"encrypted does not apply"}},
		"not a boolean":               {encryptedLocal + "encrypted = \"false\"\n", []string{"true or false"}},
		"true on a packed sftp":       {encryptedSFTP + packedLayout + "encrypted = true\n", []string{"can't encrypt yet"}},
		"true on a packed local":      {encryptedLocal + packedLayout + "encrypted = true\n", []string{"can't encrypt yet"}},
		"true on an sftp mirror":      {encryptedSFTP + "encrypted = true\n", []string{"can't encrypt yet", `"mirror" layout cannot be encrypted`}},
		"true on a local mirror":      {encryptedLocal + "encrypted = true\n", []string{"can't encrypt yet", `"mirror" layout cannot be encrypted`}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadOneDestination(t, tc.body)
			if err == nil {
				t.Fatal("Load accepted it")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want it to say %q", err, want)
				}
			}
		})
	}
}

// TestLoadRefusesRemovedSettings: the cloud types and the settings squirrel
// does not have fail the load, so no destination is written with a setting
// silently ignored.
func TestLoadRefusesRemovedSettings(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"s3":                {"type = \"s3\"\nbucket = \"b\"\nroot = \"/\"\n", "cloud transport"},
		"b2":                {"type = \"b2\"\nbucket = \"b\"\nroot = \"/\"\n", "cloud transport"},
		"gcs":               {"type = \"gcs\"\nbucket = \"b\"\nroot = \"/\"\n", "cloud transport"},
		"content-addressed": {encryptedLocal + "layout = \"content-addressed\"\n", `unknown layout "content-addressed"`},
		"checkers":          {encryptedLocal + "checkers = 4\n", `unknown field "checkers"`},
		"force_path_style":  {encryptedLocal + "force_path_style = true\n", `unknown field "force_path_style"`},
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
		"sftp without encrypted": encryptedSFTP,
		"sftp with encrypted":    encryptedSFTP + "encrypted = false\n",
		"sftp asking to encrypt": encryptedSFTP + "encrypted = true\n",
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
