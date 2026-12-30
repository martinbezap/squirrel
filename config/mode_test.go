package config

import (
	"reflect"
	"strconv"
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
	} {
		if _, err := load(lines); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want one with %q", lines, err, want)
		}
	}
}

func TestPatternsOfMutableNames(t *testing.T) {
	load := func(pattern string) error {
		_, err := Load(writeConfig(t, "[volumes.pics]\npath = \"/tmp/pics\"\nmode = \"archive\"\n"+
			"mutable_names = ["+strconv.Quote(pattern)+"]\n"))
		return err
	}
	for _, pattern := range []string{"*.xmp", "previews/", "*.lrdata/", "[ab]*/", `a\*/`, ".cache/", ".squirrel*"} {
		if err := load(pattern); err != nil {
			t.Errorf("%q: %v", pattern, err)
		}
	}
	for want, patterns := range map[string][]string{
		`write the name of a file`: {"", "/", "//", "a/*", "a/b/", "/previews/", "previews//", ".", "..", "./", "../", "a\nb", "a\nb/"},
		`syntax error in pattern`:  {"[.jpg", "[a/", `a\`, `a\/`},
		`keeps the folders`:        {".squirrel/", ".squirrel-history/", ".squirrel-staging/", ".squirrel*/"},
	} {
		for _, pattern := range patterns {
			if err := load(pattern); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%q: err = %v, want one with %q", pattern, err, want)
			}
		}
	}
}
