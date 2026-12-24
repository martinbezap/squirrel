package config

import (
	"strings"
	"testing"
)

// packedSFTP is one packed sftp destination with extra keys appended.
func packedSFTP(extra string) string {
	return "[destinations.archive]\ntype = \"sftp\"\nencrypted = false\nhost = \"h\"\nuser = \"u\"\nroot = \"/data\"\nlayout = \"packed\"\n" + extra
}

// TestLoadHashAlgoOnSFTP: a packed sftp destination defaults to sha256, an
// explicit hash squirrel runs and checks overrides it, and a mirror, which
// runs no hash command, carries none.
func TestLoadHashAlgoOnSFTP(t *testing.T) {
	cfg, err := Load(writeConfig(t, packedSFTP("")+`
[destinations.mirror]
type      = "sftp"
encrypted = false
host      = "host.example"
user      = "u"
root      = "/data"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Destinations["archive"].HashAlgo; got != "sha256" {
		t.Fatalf("HashAlgo = %q, want the sha256 default", got)
	}
	if got := cfg.Destinations["mirror"].HashAlgo; got != "" {
		t.Fatalf("HashAlgo = %q, want empty for an sftp mirror", got)
	}
	for _, algo := range []string{"md5", "sha1", "sha256", "blake3"} {
		cfg, err := Load(writeConfig(t, packedSFTP(`hash_algo = "`+algo+`"`)))
		if err != nil || cfg.Destinations["archive"].HashAlgo != algo {
			t.Fatalf("hash_algo %s: %v", algo, err)
		}
	}
}

// TestLoadRejectsHashAlgo: a hash squirrel cannot check, and the key on any
// shape that runs no command on a server, are refused.
func TestLoadRejectsHashAlgo(t *testing.T) {
	cases := map[string]string{
		"unknown":     packedSFTP(`hash_algo = "sha512"`),
		"xxh3":        packedSFTP(`hash_algo = "xxh3"`),
		"sftp mirror": "[destinations.m]\ntype = \"sftp\"\nencrypted = false\nhost = \"h\"\nuser = \"u\"\nroot = \"/d\"\nhash_algo = \"sha256\"",
		"local":       "[destinations.l]\ntype = \"local\"\nroot = \"/d\"\nlayout = \"packed\"\nhash_algo = \"sha256\"",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), "hash_algo") {
				t.Fatalf("err = %v, want a hash_algo rejection", err)
			}
		})
	}
}

// TestLoadConcurrency: every destination but kopia accepts a positive
// concurrency.
func TestLoadConcurrency(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[destinations.usb]
type        = "local"
root        = "/mnt/usb"
concurrency = 2

[destinations.archive]
type        = "sftp"
encrypted   = false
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
		{"zero", "type = \"local\"\nroot = \"/mnt/usb\"\nconcurrency = 0"},
		{"negative", "type = \"local\"\nroot = \"/mnt/usb\"\nconcurrency = -1"},
		{"string", "type = \"local\"\nroot = \"/mnt/usb\"\nconcurrency = \"4\""},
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
