package config

import (
	"strings"
	"testing"
)

// wantRefused loads a config and wants it refused with each of says.
func wantRefused(t *testing.T, body string, says ...string) {
	t.Helper()
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatalf("loaded:\n%s", body)
	}
	for _, want := range says {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to say %q", err, want)
		}
	}
}

func TestRemovedSettingsAreRefused(t *testing.T) {
	const volume = "[volumes.pics]\npath = \"/tmp/pics\"\n"
	for name, tc := range map[string]struct{ body, key, pattern string }{
		"hook section":  {volume + "[volumes.pics.hook]\ncommand = [\"true\"]\n", "volumes.pics.hook", "volumes.*.hook"},
		"empty hook":    {volume + "[volumes.pics.hook]\n", "volumes.pics.hook", "volumes.*.hook"},
		"inline hook":   {volume + "hook = { command = [\"true\"] }\n", "volumes.pics.hook", "volumes.*.hook"},
		"beside a typo": {volume + "sync_evry = \"1h\"\n[volumes.pics.hook]\ncommand = [\"true\"]\n", "volumes.pics.hook", "volumes.*.hook"},
		"scan interval": {"[agent]\nscan_interval = \"24h\"\n", "agent.scan_interval", "agent.scan_interval"},
		"scan strategy": {"[agent]\nscan_strategy = \"deep\"\n", "agent.scan_strategy", "agent.scan_strategy"},
	} {
		t.Run(name, func(t *testing.T) {
			wantRefused(t, tc.body, tc.key+": "+removedSettings[tc.pattern])
		})
	}
}

func TestRemovedDestinationTypesAreRefused(t *testing.T) {
	for typ, instead := range removedTypes {
		t.Run(typ, func(t *testing.T) {
			body := "[destinations.repo]\ntype = \"" + typ + "\"\nroot = \"/tmp/repo\"\npassword = \"s3cret\"\n" +
				"[volumes.pics]\npath = \"/tmp/pics\"\nsync_to = [\"repo\"]\n"

			wantRefused(t, body, "destinations.repo: "+instead)
		})
	}
}
