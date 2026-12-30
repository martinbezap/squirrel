package sync

import (
	"bytes"
	"database/sql"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// version is a file with a content, a size and a time of its own.
func version(name string) store.FileRow {
	return store.FileRow{Blake3: bytes.Repeat([]byte(name), 32), SizeBytes: int64(name[0]), MtimeNs: int64(name[0])}
}

// TestDecideListed covers each case of a file which the other machine lists and
// this one knows. This one had A, B and C at the path before, in this order.
func TestDecideListed(t *testing.T) {
	const present, missing, offloaded = store.StatusPresent, store.StatusMissing, store.StatusOffloaded
	cases := []struct {
		name, status, here, agreed, listed string
		want                               fetchAction
	}{
		{"the same", present, "D", "", "D", fetchAgreed},
		{"unchanged here, edited there", present, "D", "D", "E", fetchLater},
		{"unchanged here, turned back there", present, "D", "D", "B", fetchLater},
		{"edited here", present, "D", "A", "A", fetchNothing},
		{"edited on both", present, "D", "A", "E", fetchNothing},
		{"made here from the version listed", present, "D", "A", "C", fetchAgreed},
		{"made here before the version agreed on", present, "D", "C", "A", fetchNothing},
		{"never agreed", present, "D", "", "E", fetchNothing},
		{"never agreed, and here before", present, "D", "", "C", fetchNothing},
		{"gone here, unchanged there", missing, "D", "D", "D", fetchAgreed},
		{"gone here, edited there", missing, "D", "D", "E", fetchNew},
		{"gone here, and never agreed", missing, "D", "", "D", fetchNothing},
		{"gone here, never agreed, other there", missing, "D", "", "E", fetchNew},
		{"gone here, never agreed, and here before", missing, "D", "", "C", fetchNothing},
		{"edited and gone here, unchanged there", missing, "D", "A", "A", fetchNothing},
		{"freed here, the same there", offloaded, "D", "", "D", fetchAgreed},
		{"freed here, edited there", offloaded, "D", "D", "E", fetchNothing},
	}
	earlier := []store.FileRow{version("C"), version("B"), version("A")}
	for i := range earlier {
		earlier[i].Status, earlier[i].StatusChangedRunID = store.StatusSuperseded, sql.NullInt64{Int64: int64(9 - i), Valid: true}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			here, listed := version(tc.here), version(tc.listed)
			here.Status = tc.status
			var agreed []byte
			if tc.agreed != "" {
				agreed = version(tc.agreed).Blake3
			}
			file := peerFile{digest: listed.Blake3, size: listed.SizeBytes, mtimeNs: listed.MtimeNs}
			if got := decideListed(here, earlier, store.Agreement{Blake3: agreed}, file); got != tc.want {
				t.Errorf("decideListed = %d, want %d", got, tc.want)
			}
		})
	}
	here := version("D")
	here.Status = missing
	if got := decideListed(here, earlier, store.Agreement{Blake3: here.Blake3, Deleted: true}, peerFile{digest: here.Blake3}); got != fetchNothing {
		t.Errorf("a file whose deletion was sent = %d, want it to stay sent", got)
	}
	underItsTime := peerFile{digest: version("E").Blake3, size: here.SizeBytes, mtimeNs: here.MtimeNs}
	for status, want := range map[string]fetchAction{present: fetchNothing, missing: fetchNew} {
		here.Status = status
		if got := decideListed(here, earlier, store.Agreement{Blake3: here.Blake3}, underItsTime); got != want {
			t.Errorf("other bytes under the size and time of a file that is %s here = %d, want %d", status, got, want)
		}
	}
}
