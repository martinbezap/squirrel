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

func TestSelection(t *testing.T) {
	files := []string{"a", "ab", "dir/x", "dir/sub/y", "direct"}
	for _, tc := range []struct {
		selectors     Selectors
		taken, missed []string
	}{
		{selectors: Selectors{"a"}, taken: []string{"a"}},
		{selectors: Selectors{"dir"}, taken: []string{"dir/x", "dir/sub/y"}},
		{selectors: Selectors{"dir", "dir/x"}, taken: []string{"dir/x", "dir/sub/y"}},
		{selectors: Selectors{"dir/sub/y", "nope", "a/b"}, taken: []string{"dir/sub/y"}, missed: []string{"nope", "a/b"}},
		{selectors: Selectors{"."}, taken: files},
		{taken: files},
	} {
		s := Select(tc.selectors)
		taken := slices.DeleteFunc(slices.Clone(files), func(f string) bool { return !s.Takes(f) })
		if !slices.Equal(taken, tc.taken) || !slices.Equal(s.Missed(), tc.missed) {
			t.Errorf("selection %q took %q and missed %q, want %q and %q", tc.selectors, taken, s.Missed(), tc.taken, tc.missed)
		}
	}
}
