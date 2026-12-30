package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mbertschler/squirrel/syncproto"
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
		got := conflictName(tc.name, "desktop", day, tc.n)
		if got != tc.want || len(got) > maxNameBytes || !utf8.ValidString(got) {
			t.Errorf("conflictName(%q, %d) = %q (%d bytes), want %q", tc.name, tc.n, got, len(got), tc.want)
		}
		if !isConflictNameOf(got, tc.name) || isConflictNameOf(got, "other.txt") {
			t.Errorf("%q isn't told as the conflict name of %q alone", got, tc.name)
		}
	}
	for _, other := range []string{"plan.txt", "plan (edited on desktop).txt", "plan (edited on desktop, 9 December).md", "my plan (edited on desktop, 9 December).txt"} {
		if isConflictNameOf(other, "plan.txt") {
			t.Errorf("%q counts as a conflict name of plan.txt", other)
		}
	}
}

// conflictOver plans doc.md with content, which the hub has another version of,
// and returns the answers.
func (f *preStageFixture) conflictOver(t *testing.T, content string) []syncproto.PlanDisposition {
	t.Helper()
	plan, err := f.planOne(f.freshSession(t), "docs/Plan.txt", content)
	if err != nil || len(plan.Dispositions) == 0 || plan.Dispositions[0].Disposition != syncproto.DispositionConflict {
		t.Fatalf("plan = (%+v, %v), want a conflict", plan.Dispositions, err)
	}
	return plan.Dispositions
}

// TestAConflictTakesAFreeName: a name which stands on the disk or in the index is
// taken in every spelling, and the one that holds this very content is given again.
func TestAConflictTakesAFreeName(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedLocalWrite(t, t.Context(), "docs/Plan.txt", []byte(hubWork))
	name := func(n int) string { return "docs/" + conflictName("Plan.txt", "peerA", time.Now(), n) }
	f.seedLocalWrite(t, t.Context(), name(1), []byte("a first edit"))
	unlisted := filepath.Join(f.vol.Path, "docs", strings.ToUpper(filepath.Base(name(2))))
	if err := os.WriteFile(unlisted, []byte("nobody listed this"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := f.conflictOver(t, "a second edit"); len(got) != 2 || got[0].KeptAs != name(3) || got[1].Path != name(3) || got[1].Disposition != syncproto.DispositionTransfer {
		t.Errorf("a new edit = %+v, want it sent as %s", got, name(3))
	}
	if got := f.conflictOver(t, "a first edit"); len(got) != 2 || got[0].KeptAs != name(1) || got[1].Disposition != syncproto.DispositionAlreadyCorrect {
		t.Errorf("an edit sent before = %+v, want it found at %s", got, name(1))
	}
	requireContent(t, filepath.Join(f.vol.Path, "docs/Plan.txt"), hubWork)
}

// TestADryRunMovesNothingOnTheHub: it hears the same answers, and the hub's files
// stay where they are.
func TestADryRunMovesNothingOnTheHub(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, t.Context(), "doc.md", []byte(firstVersion))
	writeTree(t, f.vol.Path, "stray.txt", "never listed")
	edit, stray, copied := planEntry("doc.md", secondVersion), planEntry("stray.txt", "sent"), planEntry("copy.md", firstVersion)
	edit.Agreed = blakeHex([]byte(firstVersion))

	plan, err := f.router.planSession(t.Context(), f.newSession(), []syncproto.IndexEntry{edit, stray, copied}, true)

	want := []string{syncproto.DispositionSupersede, syncproto.DispositionTransfer, syncproto.DispositionCopyFromExisting}
	if err != nil || len(plan.Dispositions) != len(want) {
		t.Fatalf("plan = (%+v, %v)", plan.Dispositions, err)
	}
	for i, d := range plan.Dispositions {
		if d.Disposition != want[i] {
			t.Errorf("%s = %s, want %s", d.Path, d.Disposition, want[i])
		}
	}
	requireContent(t, filepath.Join(f.vol.Path, "doc.md"), firstVersion)
	requireContent(t, filepath.Join(f.vol.Path, "stray.txt"), "never listed")
	for _, rel := range []string{"copy.md", HistoryDirName} {
		if _, err := os.Lstat(filepath.Join(f.vol.Path, rel)); !os.IsNotExist(err) {
			t.Errorf("%s: %v, want nothing there", rel, err)
		}
	}
}
