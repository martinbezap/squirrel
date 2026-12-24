package keys

import (
	"reflect"
	"strings"
	"testing"
)

func TestCompare(t *testing.T) {
	one := mustAddKey(t, nil)
	two := mustAddKey(t, one)
	three := mustAddKey(t, two)
	prints := mustParse(t, string(three)).Fingerprints()
	a, b, c := prints[0], prints[1], prints[2]
	var lines []string
	for _, line := range strings.Split(string(three), "\n") {
		if strings.HasPrefix(line, "AGE-") {
			lines = append(lines, line+"\n")
		}
	}
	keyA, keyB, keyC := lines[0], lines[1], lines[2]

	for name, tc := range map[string]struct {
		file, kit string
		want      Comparison
	}{
		"the same":                 {string(two), string(two), Comparison{}},
		"comments and blank lines": {string(two), keyA + "\r\n# mine\r\n\r\n" + keyB, Comparison{}},
		"kit lacks the last key": {
			string(two), string(one),
			Comparison{KitLacks: []string{b}, KeyFileLast: b, KitLast: a},
		},
		"file lacks the last key": {
			string(one), string(two),
			Comparison{KeyFileLacks: []string{b}, KeyFileLast: a, KitLast: b},
		},
		"kit lacks a middle key": {
			string(three), keyA + keyC,
			Comparison{KitLacks: []string{b}},
		},
		"another first key": {
			string(three), keyB + keyA + keyC,
			Comparison{KeyFileFirst: a, KitFirst: b},
		},
		"another last key": {
			string(three), keyA + keyC + keyB,
			Comparison{KeyFileLast: c, KitLast: b},
		},
		"nothing in common": {
			string(one), testKey,
			Comparison{
				KitLacks: []string{a}, KeyFileLacks: []string{testKeyTag},
				KeyFileFirst: a, KitFirst: testKeyTag,
				KeyFileLast: a, KitLast: testKeyTag,
			},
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
