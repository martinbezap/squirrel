package config

import (
	"strings"
	"testing"
)

// TestCanEverGateOffload pins the structural capability predicate the
// offload fail-fast reads: the incapable shapes are an sftp mirror, which
// reads nothing back, and a kopia repository, which expires old snapshots;
// every other shape, a local mirror included, can eventually contribute a
// content-verified component.
func TestCanEverGateOffload(t *testing.T) {
	cases := []struct {
		name        string
		dest        Destination
		wantCapable bool
	}{
		{"sftp mirror", Destination{Type: "sftp", Layout: LayoutMirror}, false},
		{"packed sftp", Destination{Type: "sftp", Layout: LayoutPacked}, true},
		{"packed local", Destination{Type: "local", Layout: LayoutPacked}, true},
		{"local mirror", Destination{Type: "local", Layout: LayoutMirror}, true},
		{"kopia", Destination{Type: "kopia", Layout: LayoutMirror}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			capable, reason := c.dest.CanEverGateOffload()
			if capable != c.wantCapable {
				t.Fatalf("CanEverGateOffload() = %v (%q), want %v", capable, reason, c.wantCapable)
			}
			switch {
			case capable && reason != "":
				t.Fatalf("capable destination returned non-empty reason %q", reason)
			case !capable && !strings.Contains(reason, c.dest.Type):
				t.Fatalf("incapable reason %q should name the destination type", reason)
			}
		})
	}
}
