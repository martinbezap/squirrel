package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/syncproto"
)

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
	name := func(n int) string { return "docs/" + syncproto.ConflictName("Plan.txt", "peerA", time.Now(), n) }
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
