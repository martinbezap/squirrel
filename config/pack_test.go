package config

import (
	"strings"
	"testing"
)

// TestLoadEncryptedPackDefaults: an encrypted destination with no pack knobs set
// applies the documented defaults.
func TestLoadEncryptedPackDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[destinations.cold]
type   = "local"
root   = "/mnt/cold"
format = "encrypted"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	d := cfg.Destinations["cold"]
	if !d.Encrypted() {
		t.Fatalf("Format = %q, want %q", d.Format, FormatEncrypted)
	}
	if d.PackThreshold != 4<<20 {
		t.Fatalf("PackThreshold = %d, want %d", d.PackThreshold, 4<<20)
	}
	if d.PackSize != 128<<20 {
		t.Fatalf("PackSize = %d, want %d", d.PackSize, 128<<20)
	}
}

// TestLoadPackSize: an explicit human size string parses onto the
// destination.
func TestLoadPackSize(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[destinations.cold]
type   = "local"
root   = "/mnt/cold"
format = "encrypted"
pack_size      = "1GiB"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	d := cfg.Destinations["cold"]
	if d.PackSize != 1<<30 {
		t.Fatalf("PackSize = %d, want %d", d.PackSize, 1<<30)
	}
}

// TestLoadMirrorHasNoPacking: a mirror destination carries no pack threshold or
// size.
func TestLoadMirrorHasNoPacking(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[destinations.plain]
type = "local"
root = "/mnt/plain"
format = "mirror"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	d := cfg.Destinations["plain"]
	if d.PackThreshold != 0 || d.PackSize != 0 {
		t.Fatalf("pack knobs = (%d, %d), want both zero on a mirror",
			d.PackThreshold, d.PackSize)
	}
}

func TestLoadRejectsBadPackSizes(t *testing.T) {
	cases := []struct{ name, body string }{
		{"size-non-string", "pack_size = 42"},
		{"size-zero", `pack_size = "0B"`},
		{"size-unparseable", `pack_size = "lots"`},
		{"size-overflow", `pack_size = "100EiB"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, `
[destinations.cold]
type   = "local"
root   = "/mnt/cold"
format = "encrypted"
`+c.body+"\n"))
			if err == nil {
				t.Fatalf("expected size rejection, got nil")
			}
			if !strings.Contains(err.Error(), "pack_size") {
				t.Fatalf("err = %v, want a pack-size rejection", err)
			}
		})
	}
}

// TestLoadRejectsPackSizeOnAMirror: pack_size is confined to the encrypted
// format.
func TestLoadRejectsPackSizeOnAMirror(t *testing.T) {
	_, err := Load(writeConfig(t, `
[destinations.plain]
type   = "local"
root   = "/mnt/cold"
format = "mirror"
pack_size = "1GiB"
`))
	if err == nil || !strings.Contains(err.Error(), "pack_size") {
		t.Fatalf("err = %v, want pack_size rejection on a mirror", err)
	}
}
