package agent

import (
	"bytes"
	"database/sql"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

func versionHash(name string) []byte {
	if name == "" {
		return nil
	}
	return bytes.Repeat([]byte(name)[:1], 32)
}

// versionRow is a version of the hub with a size and time of its own.
func versionRow(name string, listedIn, replacedIn int64) store.FileRow {
	return store.FileRow{Blake3: versionHash(name), SizeBytes: int64(name[0]), MtimeNs: int64(name[0]),
		FirstSeenRunID: listedIn, StatusChangedRunID: sql.NullInt64{Int64: replacedIn, Valid: replacedIn != 0}}
}

// TestCompareVersions covers each case of a file which both machines have. The
// hub had A, B and C at the path, in this order, and now has the live one.
func TestCompareVersions(t *testing.T) {
	const (
		same, replace, behind, conflict = syncproto.DispositionAlreadyCorrect, syncproto.DispositionSupersede,
			syncproto.DispositionBehind, syncproto.DispositionConflict
	)
	cases := []struct {
		name, live, sent, agreed, want string
	}{
		{"the same, nothing agreed", "D", "D", "", same},
		{"the same, another agreed", "D", "D", "B", same},
		{"an edit of the hub's version", "D", "E", "D", replace},
		{"a turn back to an earlier version from the hub's", "D", "B", "D", replace},
		{"an old copy, nothing agreed", "D", "B", "", behind},
		{"an old copy, unchanged since", "D", "B", "B", behind},
		{"an old copy of a machine that agreed on an older one", "D", "C", "B", behind},
		{"a turn back on purpose from a version since replaced", "D", "B", "C", conflict},
		{"a turn back from a version the hub doesn't know", "D", "B", "F", conflict},
		{"an edit of a version since replaced", "D", "E", "B", conflict},
		{"an edit, nothing agreed", "D", "E", "", conflict},
	}
	replaced := []store.FileRow{versionRow("C", 3, 4), versionRow("B", 2, 3), versionRow("A", 1, 2)}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent := versionRow(tc.sent, 0, 0)
			entry := &sessionEntry{blake3: sent.Blake3, size: sent.SizeBytes, mtimeNs: sent.MtimeNs, agreed: versionHash(tc.agreed)}
			if got := compareVersions(versionRow(tc.live, 4, 0), replaced, entry); got != tc.want {
				t.Errorf("the hub has %s, the sender %s and both had %q: %s, want %s", tc.live, tc.sent, tc.agreed, got, tc.want)
			}
		})
	}
}

func TestCompareAnEditInAnArchive(t *testing.T) {
	for deleted, want := range map[bool]string{false: syncproto.DispositionConflict, true: syncproto.DispositionSupersede} {
		sent := versionRow("E", 0, 0)
		entry := &sessionEntry{blake3: sent.Blake3, size: sent.SizeBytes, mtimeNs: sent.MtimeNs,
			agreed: versionHash("D"), agreedDeleted: deleted, archived: true}
		if got := compareVersions(versionRow("D", 4, 0), nil, entry); got != want {
			t.Errorf("an edit of the hub's version, deleted on purpose %v: %s, want %s", deleted, got, want)
		}
	}
}

// TestCompareDamage: other content under the same size and time never replaces a
// good version, whatever was agreed.
func TestCompareDamage(t *testing.T) {
	good, damaged := versionRow("A", 1, 2), versionRow("A", 2, 0)
	damaged.Blake3 = versionHash("x")
	for _, agreed := range []string{"", "A", "x", "C"} {
		send := func(row store.FileRow) *sessionEntry {
			return &sessionEntry{blake3: row.Blake3, size: row.SizeBytes, mtimeNs: row.MtimeNs, agreed: versionHash(agreed)}
		}
		if got := compareVersions(damaged, []store.FileRow{good}, send(good)); got != syncproto.DispositionSupersede {
			t.Errorf("the good version over the hub's damaged one, %q agreed: %s", agreed, got)
		}
		live := good
		live.StatusChangedRunID = sql.NullInt64{}
		if got := compareVersions(live, nil, send(damaged)); got != syncproto.DispositionConflict {
			t.Errorf("a damaged one over the hub's good version, %q agreed: %s", agreed, got)
		}
	}
	cutShort := damaged
	cutShort.SizeBytes--
	entry := &sessionEntry{blake3: good.Blake3, size: good.SizeBytes, mtimeNs: good.MtimeNs, agreed: good.Blake3}
	if got := compareVersions(cutShort, []store.FileRow{good}, entry); got != syncproto.DispositionBehind {
		t.Errorf("a version of another size under the same time = %s, want it to count as an edit", got)
	}
}
