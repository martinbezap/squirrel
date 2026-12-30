package pathselect

import "testing"

func TestModeOfAPath(t *testing.T) {
	archive := Mode{Name: ModeArchive, MutableNames: []string{"*.xmp", "catalog.lrcat", "Ünicode.txt"}}
	for _, tc := range []struct {
		mode              Mode
		path              string
		archived, mutable bool
	}{
		{mode: archive, path: "trip/cat.jpg", archived: true},
		{mode: archive, path: "trip/cat.XMP", mutable: true},
		{mode: archive, path: "Catalog.LRCAT", mutable: true},
		{mode: archive, path: "u\u0308nicode.TXT", mutable: true},
		{mode: archive, path: "x.xmp/cat.jpg", archived: true},
		{mode: archive, path: "cat (edited on ben, 29 December).xmp", mutable: true},
		{mode: archive, path: "catalog (edited on ben, 29 December).lrcat", archived: true},
		{mode: Mode{Name: ModeMutable}, path: "trip/cat.jpg", mutable: true},
		{path: "trip/cat.jpg"},
		{mode: Mode{MutableNames: []string{"*.jpg"}}, path: "cat.jpg"},
	} {
		if got := tc.mode.Archived(tc.path); got != tc.archived {
			t.Errorf("%+v: Archived(%q) = %t, want %t", tc.mode, tc.path, got, tc.archived)
		}
		if got := tc.mode.Mutable(tc.path); got != tc.mutable {
			t.Errorf("%+v: Mutable(%q) = %t, want %t", tc.mode, tc.path, got, tc.mutable)
		}
	}
}
