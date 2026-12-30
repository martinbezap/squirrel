package status

import (
	"testing"

	"github.com/mbertschler/squirrel/deletions"
)

func TestChangedLabel(t *testing.T) {
	one, two := []string{"cat.jpg"}, []string{"cat.jpg", "dog.jpg"}
	const index = " `squirrel index pictures` names "
	for want, changes := range map[string]deletions.Changes{
		"1 edited file in this archive, cat.jpg: the next sync brings the original back and keeps your version beside it." + index + "it.":                                            {Edited: one},
		"2 edited files in this archive, such as cat.jpg: the next sync brings the originals back and keeps your versions beside them." + index + "them.":                             {Edited: two},
		"1 missing file in this archive, cat.jpg: the next sync brings it back." + index + "it.":                                                                                      {Missing: one},
		"2 missing files in this archive, such as cat.jpg: the next sync brings them back." + index + "them.":                                                                         {Missing: two},
		"1 edited file and 1 missing in this archive, such as cat.jpg: the next sync brings the originals back and keeps your version of the edited one beside it." + index + "them.": {Edited: one, Missing: []string{"bird.jpg"}},
		"2 edited files and 1 missing in this archive, such as cat.jpg: the next sync brings the originals back and keeps your versions beside them." + index + "them.":               {Edited: two, Missing: []string{"bird.jpg"}},
		"": {Renamed: []deletions.Rename{{From: "cat.jpg", To: "kitten.jpg"}}},
	} {
		changes.Heard = true
		v := VolumeStatus{Name: "pictures", Changed: changes}
		if got := ChangedLabel(v); got != want {
			t.Errorf("%+v:\n got %q\nwant %q", changes, got, want)
		}
		v.Changed.Heard = false
		if got := ChangedLabel(v); got != "" {
			t.Errorf("%+v from a machine which has not heard the mode: %q", changes, got)
		}
	}
}
