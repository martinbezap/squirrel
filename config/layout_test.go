package config

import (
	"strings"
	"testing"
)

func TestLoadDestinationLayoutDefaultsToMirror(t *testing.T) {
	p := writeConfig(t, `
[destinations.offsite]
type = "sftp"
encrypted = false
host = "example"
user = "u"
root = "/data"
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Destinations["offsite"].Layout; got != LayoutMirror {
		t.Fatalf("Layout = %q, want %q", got, LayoutMirror)
	}
}

func TestLoadDestinationExplicitMirrorLayout(t *testing.T) {
	p := writeConfig(t, `
[destinations.scratch]
type   = "local"
root   = "/tmp/dst"
layout = "mirror"
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Destinations["scratch"].Layout; got != LayoutMirror {
		t.Fatalf("Layout = %q, want %q", got, LayoutMirror)
	}
}

func TestLoadRejectsUnknownLayout(t *testing.T) {
	p := writeConfig(t, `
[destinations.offsite]
type   = "sftp"
encrypted = false
host   = "example"
user   = "u"
root   = "/data"
layout = "object-store"
`)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), `unknown layout "object-store"`) {
		t.Fatalf("expected unknown-layout error, got %v", err)
	}
}
