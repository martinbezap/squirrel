package config

import (
	"strings"
	"testing"
)

// TestLoadConcurrency: every destination but kopia accepts a positive
// concurrency.
func TestLoadConcurrency(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[destinations.usb]
type        = "local"
format      = "mirror"
root        = "/mnt/usb"
concurrency = 2

[destinations.archive]
type        = "sftp"
format      = "mirror"
host        = "host.example"
user        = "u"
root        = "/data"
concurrency = 16
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Destinations["usb"].Concurrency; got != 2 {
		t.Fatalf("usb Concurrency = %d, want 2", got)
	}
	if got := cfg.Destinations["archive"].Concurrency; got != 16 {
		t.Fatalf("archive Concurrency = %d, want 16", got)
	}
}

func TestLoadRejectsBadConcurrency(t *testing.T) {
	cases := []struct{ name, body string }{
		{"zero", "type = \"local\"\nroot = \"/mnt/usb\"\nformat = \"mirror\"\nconcurrency = 0"},
		{"negative", "type = \"local\"\nroot = \"/mnt/usb\"\nformat = \"mirror\"\nconcurrency = -1"},
		{"string", "type = \"local\"\nroot = \"/mnt/usb\"\nformat = \"mirror\"\nconcurrency = \"4\""},
		{"kopia", "type = \"kopia\"\nroot = \"/repo\"\npassword = \"pw\"\nconcurrency = 4"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, "[destinations.d]\n"+c.body+"\n"))
			if err == nil || !strings.Contains(err.Error(), "concurrency") {
				t.Fatalf("err = %v, want concurrency rejection", err)
			}
		})
	}
}
