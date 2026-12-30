package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

const deletedPath = "trips/a.txt"

func (f *preStageFixture) deletes(t *testing.T, sess *peerSession, rel, content string, dryRun bool) string {
	t.Helper()
	resp, err := f.router.deleteAndPlan(t.Context(), sess, syncproto.PlanRequest{
		Deletions: []syncproto.DeletedFile{{Path: rel, Blake3Hex: blakeHex([]byte(content))}}, DryRun: dryRun})
	if err != nil || len(resp.Deletions) != 1 || resp.Deletions[0].Path != rel {
		t.Fatalf("answer = %+v, %v", resp, err)
	}
	return resp.Deletions[0].Disposition
}

// historyOf is the content of every file in the history, by name.
func (f *preStageFixture) historyOf(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(filepath.Join(f.vol.Path, HistoryDirName), func(at string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) || err == nil && !d.Type().IsRegular() {
			return nil
		}
		body, readErr := os.ReadFile(at)
		out = append(out, filepath.Base(at)+": "+string(body))
		return errors.Join(err, readErr)
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *preStageFixture) requireMark(t *testing.T, rel string, want bool) {
	t.Helper()
	if got, err := f.store.KeepsDeleted(t.Context(), f.volID, rel); err != nil || got != want {
		t.Errorf("%s counts as deleted: %v, %v, want %v", rel, got, err, want)
	}
}

// TestTheHubDeletesOneVersion: the one the sender names, into the history. Whatever
// else is at the path stays.
func TestTheHubDeletesOneVersion(t *testing.T) {
	seeded := func(t *testing.T, f *preStageFixture) {
		f.seedIndexedFile(t, t.Context(), deletedPath, []byte(firstVersion))
	}
	disk := func(f *preStageFixture) string { return filepath.Join(f.vol.Path, deletedPath) }
	cases := map[string]struct {
		has    func(t *testing.T, f *preStageFixture)
		sends  string
		want   string
		onDisk string
	}{
		"the version it has": {seeded, firstVersion, syncproto.DispositionDeleted, ""},
		"another version":    {seeded, secondVersion, syncproto.DispositionKept, firstVersion},
		"an edit no scan has seen": {func(t *testing.T, f *preStageFixture) {
			seeded(t, f)
			writeTree(t, f.vol.Path, deletedPath, hubWork)
		}, firstVersion, syncproto.DispositionKept, hubWork},
		"a file gone from its disk": {func(t *testing.T, f *preStageFixture) {
			seeded(t, f)
			if err := os.Remove(disk(f)); err != nil {
				t.Fatal(err)
			}
		}, firstVersion, syncproto.DispositionKept, ""},
		"a file it never had": {func(*testing.T, *preStageFixture) {}, firstVersion, syncproto.DispositionKept, ""},
		"a version whose last copy is lost": {func(t *testing.T, f *preStageFixture) {
			seeded(t, f)
			if err := f.store.SupersedeLivePath(t.Context(), f.volID, f.newSession().receiverRunID, deletedPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(disk(f)); err != nil {
				t.Fatal(err)
			}
		}, firstVersion, syncproto.DispositionKept, ""},
		"a file nobody listed": {func(t *testing.T, f *preStageFixture) {
			writeTree(t, f.vol.Path, deletedPath, firstVersion)
		}, firstVersion, syncproto.DispositionKept, firstVersion},
		"a folder that became a link": {func(t *testing.T, f *preStageFixture) {
			seeded(t, f)
			moved := filepath.Join(f.vol.Path, "moved")
			if err := os.Rename(filepath.Dir(disk(f)), moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, filepath.Dir(disk(f))); err != nil {
				t.Fatal(err)
			}
		}, firstVersion, syncproto.DispositionKept, firstVersion},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newPreStageFixture(t)
			c.has(t, f)
			sess := f.newSession()

			if got := f.deletes(t, sess, deletedPath, c.sends, false); got != c.want {
				t.Errorf("answer = %q, want %q", got, c.want)
			}

			deleted := c.want == syncproto.DispositionDeleted
			f.requireMark(t, deletedPath, deleted)
			body, err := os.ReadFile(disk(f))
			if string(body) != c.onDisk || (c.onDisk == "") != errors.Is(err, os.ErrNotExist) {
				t.Errorf("on disk: %q, %v, want %q", body, err, c.onDisk)
			}
			if got := f.historyOf(t); deleted != slices.Equal(got, []string{"a.txt: " + firstVersion}) || !deleted && len(got) != 0 {
				t.Errorf("history = %q", got)
			}
			if (sess.deletions == 1) != deleted {
				t.Errorf("the session counts %d deletions", sess.deletions)
			}
		})
	}
}

// TestADeletionIsAnsweredTheSameTwice, and it doesn't touch the folder again.
func TestADeletionIsAnsweredTheSameTwice(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, t.Context(), deletedPath, []byte(firstVersion))
	for range 2 {
		if got := f.deletes(t, f.newSession(), deletedPath, firstVersion, false); got != syncproto.DispositionDeleted {
			t.Errorf("answer = %q", got)
		}
	}
	if got := f.historyOf(t); len(got) != 1 {
		t.Errorf("history = %q", got)
	}
}

// TestADeletionLeavesAFileNoScanHasSeen, at a path where one was deleted before.
func TestADeletionLeavesAFileNoScanHasSeen(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, t.Context(), deletedPath, []byte(firstVersion))
	f.deletes(t, f.newSession(), deletedPath, firstVersion, false)
	writeTree(t, f.vol.Path, deletedPath, hubWork)

	for _, dryRun := range []bool{true, false} {
		if got := f.deletes(t, f.newSession(), deletedPath, firstVersion, dryRun); got != syncproto.DispositionKept {
			t.Errorf("answer = %q, dry run: %v", got, dryRun)
		}
	}
	if body, err := os.ReadFile(filepath.Join(f.vol.Path, deletedPath)); err != nil || string(body) != hubWork {
		t.Errorf("on disk: %q, %v", body, err)
	}
}

// TestADeletionCutAfterTheMoveIsMadeGood: the file is in the history, and nothing says
// yet that it was deleted.
func TestADeletionCutAfterTheMoveIsMadeGood(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, t.Context(), deletedPath, []byte(firstVersion))
	if err := f.router.moveAside(t.Context(), f.newSession(), deletedPath); err != nil {
		t.Fatal(err)
	}
	f.requireMark(t, deletedPath, false)

	if got := f.deletes(t, f.newSession(), deletedPath, secondVersion, false); got != syncproto.DispositionKept {
		t.Errorf("another version: %q, want kept", got)
	}
	if got := f.deletes(t, f.newSession(), deletedPath, firstVersion, false); got != syncproto.DispositionDeleted {
		t.Errorf("answer = %q, want deleted", got)
	}
	f.requireMark(t, deletedPath, true)
}

func TestADryRunDeletesNothingOnTheHub(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, t.Context(), deletedPath, []byte(firstVersion))
	if got := f.deletes(t, f.newSession(), deletedPath, firstVersion, true); got != syncproto.DispositionDeleted {
		t.Errorf("answer = %q", got)
	}
	f.requireMark(t, deletedPath, false)
	if len(f.historyOf(t)) != 0 {
		t.Error("the dry run moved the file")
	}
}

func TestTheHubRefusesAStrangeDeletion(t *testing.T) {
	f := newPreStageFixture(t)
	for _, file := range []syncproto.DeletedFile{
		{Path: "../out", Blake3Hex: blakeHex([]byte("x"))},
		{Path: HistoryDirName + "/run-1/a", Blake3Hex: blakeHex([]byte("x"))},
		{Path: "a", Blake3Hex: "12"},
	} {
		if _, err := f.router.deleteAndPlan(t.Context(), f.newSession(), syncproto.PlanRequest{Deletions: []syncproto.DeletedFile{file}}); err == nil {
			t.Errorf("%+v went through", file)
		}
	}
	f.vol.Ignored = pathselect.Names{".DS_Store"}
	f.seedIndexedFile(t, t.Context(), "trips/.DS_Store", []byte("a view"))
	if got := f.deletes(t, f.newSession(), "trips/.DS_Store", "a view", false); got != syncproto.DispositionKept {
		t.Errorf("an ignored name: %q, want kept", got)
	}
}

// TestAnEntryAtADeletedPath: a version the hub had before stays away. A new one, or
// one that the sender put back, ends the deletion.
func TestAnEntryAtADeletedPath(t *testing.T) {
	for name, c := range map[string]struct {
		content, agreed string
		agreedDeleted   bool
		lostCopy        bool
		want            string
	}{
		"the deleted version":                         {content: secondVersion, want: syncproto.DispositionDeleted},
		"the deleted version, agreed on":              {content: secondVersion, agreed: secondVersion, want: syncproto.DispositionDeleted},
		"the version before":                          {content: firstVersion, agreed: firstVersion, want: syncproto.DispositionDeleted},
		"the version before, put back over the later": {content: firstVersion, agreed: secondVersion, want: syncproto.DispositionTransfer},
		"the deleted version, put back":               {content: secondVersion, agreed: secondVersion, agreedDeleted: true, want: syncproto.DispositionTransfer},
		"a new version":                               {content: hubWork, agreed: secondVersion, want: syncproto.DispositionTransfer},
		"the deleted version, whose copy is lost":     {content: secondVersion, lostCopy: true, want: syncproto.DispositionTransfer},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPreStageFixture(t)
			f.seedIndexedFile(t, t.Context(), "doc.md", []byte(firstVersion))
			edit := planEntry("doc.md", secondVersion)
			edit.Agreed = blakeHex([]byte(firstVersion))
			sess := f.newSession()
			if _, err := f.router.planSession(t.Context(), sess, []syncproto.IndexEntry{edit}, false); err != nil {
				t.Fatal(err)
			}
			f.upload(t, sess, "doc.md", []byte(secondVersion))
			next := f.freshSession(t)
			if got := f.deletes(t, next, "doc.md", secondVersion, false); got != syncproto.DispositionDeleted {
				t.Fatalf("answer = %q", got)
			}
			if c.lostCopy {
				if err := os.RemoveAll(filepath.Join(f.vol.Path, HistoryDirName)); err != nil {
					t.Fatal(err)
				}
				if err := volmark.Write(f.vol.Path, volmark.Marker{Volume: "pics"}); err != nil {
					t.Fatal(err)
				}
				if _, err := index.Index(t.Context(), f.store, f.vol.Path, index.Options{Name: "pics"}); err != nil {
					t.Fatal(err)
				}
			}

			entry := planEntry("doc.md", c.content)
			entry.AgreedDeleted = c.agreedDeleted
			if c.agreed != "" {
				entry.Agreed = blakeHex([]byte(c.agreed))
			}
			last := f.newSession()
			last.receiverRunID = next.receiverRunID
			plan, err := f.router.planSession(t.Context(), last, []syncproto.IndexEntry{entry}, false)
			if err != nil || plan.Dispositions[0].Disposition != c.want {
				t.Fatalf("answer = %+v, %v, want %q", plan.Dispositions, err, c.want)
			}
			if c.want == syncproto.DispositionTransfer {
				f.upload(t, last, "doc.md", []byte(c.content))
				f.requireMark(t, "doc.md", false)
			}
		})
	}
}

// TestARenamedFileIsNotSentAgain: the hub copies it from where the deletion of the
// same session moved it.
func TestARenamedFileIsNotSentAgain(t *testing.T) {
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, t.Context(), deletedPath, []byte(firstVersion))
	resp, err := f.router.deleteAndPlan(t.Context(), f.newSession(), syncproto.PlanRequest{
		Deletions: []syncproto.DeletedFile{{Path: deletedPath, Blake3Hex: blakeHex([]byte(firstVersion))}},
		Entries:   []syncproto.IndexEntry{planEntry("travels/a.txt", firstVersion)}})
	if err != nil || resp.Dispositions[0].Disposition != syncproto.DispositionCopyFromExisting || !strings.HasPrefix(resp.Dispositions[0].CopyFromPath, HistoryDirName) {
		t.Fatalf("answer = %+v, %v", resp, err)
	}
	if body, err := os.ReadFile(filepath.Join(f.vol.Path, "travels/a.txt")); err != nil || string(body) != firstVersion {
		t.Errorf("travels/a.txt = %q, %v", body, err)
	}
	if row, err := f.store.GetByPath(t.Context(), f.volID, "travels/a.txt"); err != nil || row.Status != store.StatusPresent {
		t.Errorf("its row = %+v, %v", row, err)
	}
}
