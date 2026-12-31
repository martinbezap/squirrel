package status

import (
	"testing"

	"github.com/mbertschler/squirrel/deletions"
)

func TestChangedLabel(t *testing.T) {
	v := VolumeStatus{Name: "pictures", Changed: deletions.Changes{Heard: true, Edited: []string{"cat.jpg"}, Missing: []string{"bird.jpg", "dog.jpg"}}}
	want := "1 edited and 2 missing file(s) in this archive, such as cat.jpg: the next sync brings the originals back " +
		"and keeps your edited versions beside them. `squirrel index pictures` names them."
	if got := ChangedLabel(v); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	renamed := []deletions.Rename{{From: "cat.jpg", To: "kitten.jpg"}}
	for _, silent := range []deletions.Changes{{Heard: true, Renamed: renamed}, {Edited: []string{"cat.jpg"}}} {
		v.Changed = silent
		if got := ChangedLabel(v); got != "" {
			t.Errorf("%+v: got %q, want no line", silent, got)
		}
	}
}
