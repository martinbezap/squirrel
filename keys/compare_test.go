package keys

import (
	"reflect"
	"strings"
	"testing"
)

func TestCompare(t *testing.T) {
	one := mustAddKey(t, nil)
	two := mustAddKey(t, one)
	full := mustParse(t, string(two))
	a, b := full.Fingerprints()[0], full.Fingerprints()[1]
	var keyA, keyB string
	for _, line := range strings.Split(string(two), "\n") {
		if strings.HasPrefix(line, "AGE-") {
			keyA, keyB = keyB, line
		}
	}

	for name, tc := range map[string]struct {
		file, kit string
		want      Comparison
	}{
		"the same":                 {string(two), string(two), Comparison{}},
		"comments and blank lines": {string(two), keyA + "\r\n\r\n# mine\r\n" + keyB, Comparison{}},
		"kit lacks a key":          {string(two), string(one), Comparison{KitLacks: []string{b}}},
		"file lacks a key":         {string(one), string(two), Comparison{KeyFileLacks: []string{b}}},
		"another first key": {
			string(two), keyB + "\n" + keyA,
			Comparison{KeyFileFirst: a, KitFirst: b},
		},
		"nothing in common": {
			string(one), testKey,
			Comparison{KitLacks: []string{a}, KeyFileLacks: []string{testKeyTag}, KeyFileFirst: a, KitFirst: testKeyTag},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := Compare(mustParse(t, tc.file), mustParse(t, tc.kit))
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Compare = %+v, want %+v", got, tc.want)
			}
			if got.Match() != reflect.DeepEqual(tc.want, Comparison{}) {
				t.Errorf("Match = %v", got.Match())
			}
		})
	}
}
