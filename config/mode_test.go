package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/pathselect"
)

func TestVolumeMode(t *testing.T) {
	load := func(lines string) (*Config, error) {
		return Load(writeConfig(t, "[volumes.pics]\npath = \"/tmp/pics\"\n"+lines))
	}
	for lines, want := range map[string]pathselect.Mode{
		``:                 {},
		`mode = "mutable"`: {Name: pathselect.ModeMutable},
		`mode = "archive"` + "\n" + `mutable_names = ["*.xmp", "catalog.lrcat"]`: {
			Name: pathselect.ModeArchive, MutableNames: []string{"*.xmp", "catalog.lrcat"}},
	} {
		cfg, err := load(lines)
		if err != nil {
			t.Fatalf("%q: %v", lines, err)
		}
		if got := cfg.Volumes["pics"].Mode; !reflect.DeepEqual(got, want) {
			t.Errorf("%q gave %+v, want %+v", lines, got, want)
		}
	}
	for lines, want := range map[string]string{
		`mode = "immutable"`:                                    `write "archive" or "mutable"`,
		`mutable_names = ["a"]`:                                 `mutable_names needs mode = "archive"`,
		`mode = "mutable"` + "\n" + `mutable_names = ["a"]`:     `mutable_names needs mode = "archive"`,
		`mode = "archive"` + "\n" + `mutable_names = ["a/*"]`:   "without a folder",
		`mode = "archive"` + "\n" + `mutable_names = [""]`:      "without a folder",
		`mode = "archive"` + "\n" + `mutable_names = ["[.jpg"]`: "syntax error in pattern",
	} {
		if _, err := load(lines); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want one with %q", lines, err, want)
		}
	}
}
