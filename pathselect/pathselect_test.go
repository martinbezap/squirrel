package pathselect

import (
	"slices"
	"testing"
)

func TestClean(t *testing.T) {
	got, err := Clean([]string{"a/b/", "./c", ".", "./"})
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if !slices.Equal(got, Selectors{"a/b", "c", ".", "."}) {
		t.Fatalf("cleaned = %v, want [a/b c . .]", got)
	}
	for _, bad := range []string{"", "/abs/path", "../escape", "a/../../b", "a/..", "b/c/../.."} {
		if _, err := Clean([]string{bad}); err == nil {
			t.Fatalf("Clean(%q) succeeded, want refusal", bad)
		}
	}
}

func TestPick(t *testing.T) {
	files := []string{"a", "ab", "dir/x", "dir/sub/y", "direct"}
	same := func(s string) string { return s }
	for _, tc := range []struct {
		selectors, picked, missed Selectors
	}{
		{selectors: Selectors{"a"}, picked: Selectors{"a"}},
		{selectors: Selectors{"dir"}, picked: Selectors{"dir/x", "dir/sub/y"}},
		{selectors: Selectors{"dir/sub/y", "nope", "a/b"}, picked: Selectors{"dir/sub/y"}, missed: Selectors{"nope", "a/b"}},
		{selectors: Selectors{"."}, picked: files},
		{selectors: nil},
	} {
		picked, missed := Pick(tc.selectors, files, same)
		if !slices.Equal(picked, tc.picked) || !slices.Equal(missed, tc.missed) {
			t.Errorf("Pick(%q) = (%q, %q), want (%q, %q)", tc.selectors, picked, missed, tc.picked, tc.missed)
		}
	}
}
