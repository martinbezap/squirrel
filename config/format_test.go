package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDestinationFormats(t *testing.T) {
	for name, body := range map[string]string{
		"encrypted on sftp":  encryptedSFTP + encryptedFormat,
		"encrypted on local": encryptedLocal + encryptedFormat,
		"mirror on sftp":     encryptedSFTP + mirrorFormat,
		"mirror on local":    encryptedLocal + mirrorFormat,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadOneDestination(t, body)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			d := cfg.Destinations["d"]
			keyFile := ""
			if d.Encrypted() {
				keyFile = filepath.Join(filepath.Dir(cfg.Path), "key.txt")
			}
			if d.Encrypted() != strings.Contains(body, encryptedFormat) || d.KeyFile != keyFile {
				t.Fatalf("Format = %q, KeyFile = %q", d.Format, d.KeyFile)
			}
		})
	}
}

func TestLoadRefusesFormat(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"none on sftp":  {encryptedSFTP, []string{"destinations.d.format: write one", `format = "mirror"`, `format = "encrypted"`}},
		"none on local": {encryptedLocal, []string{"destinations.d.format: write one", `format = "mirror"`, `format = "encrypted"`}},
		"unknown":       {encryptedLocal + "format = \"packed\"\n", []string{`unknown format "packed"`, `format = "encrypted"`}},
		"not a string":  {encryptedLocal + "format = true\n", []string{"format"}},
	} {
		t.Run(name, func(t *testing.T) {
			wantRefused(t, "[destinations.d]\n"+tc.body, tc.want...)
		})
	}
}

// TestLoadRefusesLayoutAndEncrypted: each way an older config spelled a format
// is refused with the line that replaces it.
func TestLoadRefusesLayoutAndEncrypted(t *testing.T) {
	const (
		packed    = "layout = \"packed\"\n"
		mirrored  = "layout = \"mirror\"\n"
		encrypted = "encrypted = true\n"
		clear     = "encrypted = false\n"
		toMirror  = `write format = "mirror" in place of layout and encrypted`
		toBoth    = `write format = "encrypted" in place of layout`
		gone      = "destinations.d.layout: the packed format without encryption is gone"
	)
	for name, tc := range map[string]struct{ body, want string }{
		"packed and encrypted":  {encryptedSFTP + packed + encrypted, `destinations.d.layout: write format = "encrypted" in place of layout = "packed"`},
		"packed in the clear":   {encryptedSFTP + packed + clear, gone},
		"packed, nothing else":  {encryptedLocal + packed, gone},
		"packed beside format":  {encryptedLocal + packed + encryptedFormat, gone},
		"encrypted alone":       {encryptedLocal + encrypted, "destinations.d.encrypted: " + toBoth},
		"encrypted mirror":      {encryptedLocal + mirrored + encrypted, "destinations.d.layout: " + toBoth},
		"mirror":                {encryptedLocal + mirrored, "destinations.d.layout: " + toMirror},
		"mirror in the clear":   {encryptedSFTP + mirrored + clear, toMirror},
		"clear":                 {encryptedSFTP + clear, "destinations.d.encrypted: " + toMirror},
		"encrypted as a string": {encryptedLocal + "encrypted = \"true\"\n", `format = "encrypted"`},
		"unknown layout":        {encryptedLocal + "layout = \"object-store\"\n", `format = "encrypted"`},
		"content-addressed":     {encryptedSFTP + "layout = \"content-addressed\"\n", "the content-addressed layout is gone"},
	} {
		t.Run(name, func(t *testing.T) {
			wantRefused(t, "[destinations.d]\n"+tc.body, tc.want)
		})
	}
}
