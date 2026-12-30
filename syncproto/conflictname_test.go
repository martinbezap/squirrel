package syncproto

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestConflictName(t *testing.T) {
	day := time.Date(2026, time.December, 9, 23, 0, 0, 0, time.UTC)
	long := strings.Repeat("ä", 126) + ".txt"
	cases := []struct {
		name string
		n    int
		want string
	}{
		{"plan.txt", 1, "plan (edited on desktop, 9 December).txt"},
		{"plan.txt", 3, "plan (edited on desktop, 9 December, 3).txt"},
		{"plan", 1, "plan (edited on desktop, 9 December)"},
		{".profile", 1, ".profile (edited on desktop, 9 December)"},
		{"backup.tar.gz", 1, "backup.tar (edited on desktop, 9 December).gz"},
		{"ends with a dot.", 1, "ends with a dot (edited on desktop, 9 December)."},
		{long, 1, strings.Repeat("ä", 109) + " (edited on desktop, 9 December).txt"},
		{"a." + strings.Repeat("x", 250), 1, ("a." + strings.Repeat("x", 250))[:255-32] + " (edited on desktop, 9 December)"},
	}
	for _, tc := range cases {
		got := ConflictName(tc.name, "desktop", day, tc.n)
		if got != tc.want || len(got) > maxNameBytes || !utf8.ValidString(got) {
			t.Errorf("ConflictName(%q, %d) = %q (%d bytes), want %q", tc.name, tc.n, got, len(got), tc.want)
		}
		if !IsConflictNameOf(got, tc.name) || IsConflictNameOf(got, "other.txt") {
			t.Errorf("%q isn't told as the conflict name of %q alone", got, tc.name)
		}
	}
	for _, other := range []string{"plan.txt", "plan (edited on desktop).txt", "plan (edited on desktop, 9 December).md", "my plan (edited on desktop, 9 December).txt"} {
		if IsConflictNameOf(other, "plan.txt") {
			t.Errorf("%q counts as a conflict name of plan.txt", other)
		}
	}
}
