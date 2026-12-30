package config

import (
	"maps"
	"strings"
	"testing"
	"time"
)

const cadenceConfig = `
[volumes.docs]
path             = "/data/docs"
sync_to          = ["required", "own", "spare", "cold"]
offload_requires = ["required", "own"]

[destinations.required]
type = "local"
root = "/backup/required"
format = "mirror"

[destinations.own]
type              = "local"
format            = "mirror"
root              = "/backup/own"
verify_every      = "24h"
verify_warn_after = "72h"

[destinations.spare]
type = "local"
root = "/backup/spare"
format = "mirror"

[destinations.cold]
type     = "kopia"
root     = "/backup/cold"
password = "p"
`

func TestVerifyCadences(t *testing.T) {
	const week = 168 * time.Hour
	cases := []struct {
		name  string
		agent string
		want  map[string]time.Duration
	}{
		{"by default", "", map[string]time.Duration{"required": week, "own": 24 * time.Hour}},
		{"under an [agent] verify_every", "[agent]\nverify_every = \"48h\"\n", map[string]time.Duration{
			"required": 48 * time.Hour, "own": 24 * time.Hour, "spare": 48 * time.Hour,
		}},
		{"under an [agent] block without one", "[agent]\n", map[string]time.Duration{"required": week, "own": 24 * time.Hour}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tc.agent+cadenceConfig))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.VerifyCadences(); !maps.Equal(got, tc.want) {
				t.Errorf("VerifyCadences = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVerifyWarnAfter(t *testing.T) {
	cases := []struct {
		name          string
		agent         string
		required, own time.Duration
	}{
		{"by default", "", 720 * time.Hour, 72 * time.Hour},
		{"under an [agent] verify_warn_after", "[agent]\nverify_warn_after = \"240h\"\n", 240 * time.Hour, 72 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tc.agent+cadenceConfig))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.VerifyWarnAfter("required"); got != tc.required {
				t.Errorf("VerifyWarnAfter(required) = %s, want %s", got, tc.required)
			}
			if got := cfg.VerifyWarnAfter("own"); got != tc.own {
				t.Errorf("VerifyWarnAfter(own) = %s, want %s", got, tc.own)
			}
		})
	}
}

func TestVerifyWarnAfterRefusals(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"on kopia": {
			"[destinations.cold]\ntype = \"kopia\"\nroot = \"/c\"\npassword = \"p\"\nverify_warn_after = \"72h\"\n",
			`verify_warn_after does not apply to type "kopia"`,
		},
		"a negative duration": {
			"[destinations.usb]\ntype = \"local\"\nroot = \"/u\"\nformat = \"mirror\"\nverify_warn_after = \"-1h\"\n",
			"verify_warn_after must be a positive duration",
		},
		"nonsense in [agent]": {"[agent]\nverify_warn_after = \"soon\"\n", `verify_warn_after "soon"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load = %v, want an error with %q", err, tc.want)
			}
		})
	}
}
