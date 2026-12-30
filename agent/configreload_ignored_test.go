package agent

import (
	"slices"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
)

// TestAChangeOfIgnoredNamesReloads under its own key, and leaves [volumes] out.
func TestAChangeOfIgnoredNamesReloads(t *testing.T) {
	with := func(names ...string) *config.Config {
		ignored := pathselect.Names(names)
		return &config.Config{IgnoredNames: ignored, Volumes: map[string]*config.Volume{"pics": {Name: "pics", Ignored: ignored}}}
	}
	applied, pending := configChanges(with(".DS_Store"), with(".DS_Store"), with("Thumbs.db"))
	if !slices.Equal(applied, []string{keyIgnoredNames}) || len(pending) != 0 {
		t.Errorf("applied %q, pending %q", applied, pending)
	}
}
