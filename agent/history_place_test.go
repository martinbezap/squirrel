//go:build unix

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// oldRuns is more run folders than any sync of these tests reaches.
const oldRuns = 30

// oldCopies writes into top what an older index of the hub preserved at rel: one
// made anew counts its runs from 1 again.
func (p *droppedPair) oldCopies(t *testing.T, top, rel string) {
	t.Helper()
	for run := 1; run <= oldRuns; run++ {
		writeTree(t, p.hubVol.Path, filepath.Join(top, fmt.Sprintf("run-%d", run), rel), fmt.Sprintf("old %d", run))
	}
}

func (p *droppedPair) requireOldCopies(t *testing.T, top, rel string) {
	t.Helper()
	for run := 1; run <= oldRuns; run++ {
		abs := filepath.Join(p.hubVol.Path, top, fmt.Sprintf("run-%d", run), rel)
		if got, err := os.ReadFile(abs); string(got) != fmt.Sprintf("old %d", run) {
			t.Errorf("the old copy in run-%d holds (%q, %v)", run, got, err)
		}
	}
}

// TestOldCopiesInTheHistoryStay pins that each way a sync moves a file into the
// hub's history takes a place which holds nothing.
func TestOldCopiesInTheHistoryStay(t *testing.T) {
	cases := map[string]struct {
		// synced is on both machines before, unlisted only on the hub's disk.
		synced, unlisted map[string]string
		// old is where an older index left copies, then what the laptop has next.
		old, gone string
		then      map[string]string
		// moved is what the sync takes off its path.
		moved, content string
	}{
		"an edit": {
			synced: map[string]string{"a.txt": "first"}, old: "a.txt",
			then: map[string]string{"a.txt": "second one"}, moved: "a.txt", content: "first",
		},
		"an upload over an unlisted file": {
			unlisted: map[string]string{"a.txt": "made here"}, old: "a.txt",
			then: map[string]string{"a.txt": "sent"}, moved: "a.txt", content: "made here",
		},
		"a copy over an unlisted file": {
			synced: map[string]string{"a.txt": "same"}, unlisted: map[string]string{"b.txt": "made here"}, old: "b.txt",
			then: map[string]string{"b.txt": "same"}, moved: "b.txt", content: "made here",
		},
		"a folder for a file": {
			synced: map[string]string{"a": "one file"}, old: "a", gone: "a",
			then: map[string]string{"a/x.txt": "file x"}, moved: "a", content: "one file",
		},
		"a file where a folder goes": {
			synced: map[string]string{"a/x.txt": "first"}, old: "a",
			then: map[string]string{"a/x.txt": "second one"}, moved: "a/x.txt", content: "first",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			p.laptopHas(t, tc.synced)
			p.pushOK(t)
			for rel, content := range tc.unlisted {
				writeTree(t, p.hubVol.Path, rel, content)
			}
			p.oldCopies(t, HistoryDirName, tc.old)
			if tc.gone != "" {
				p.laptopSwaps(t, tc.gone, tc.then)
			} else {
				p.laptopHas(t, tc.then)
			}

			p.pushOK(t)

			p.requireOldCopies(t, HistoryDirName, tc.old)
			p.requireMovedToHistory(t, tc.moved, tc.content)
			for rel, content := range tc.then {
				p.requireSenders(t, rel, content)
			}
		})
	}
}

// TestOldConflictCopiesStay pins that a conflict is kept beside the copies of an
// older index, and named where it went.
func TestOldConflictCopiesStay(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.writeOnHub(t, hubEdit)
	p.indexHub(t)
	p.oldCopies(t, ConflictsDirName, droppedPath)

	rep := p.send(t, thirdVersion)

	p.requireOldCopies(t, ConflictsDirName, droppedPath)
	p.requireConflict(t, rep, thirdVersion, hubEdit)
	p.requireNamed(t, droppedPath)
	latches, err := p.hub.ListContestedPaths(t.Context())
	if err != nil || len(latches) != 1 || latches[0].PreservedAtPath != rep.NodeConflicts[0].PreservedAtPath {
		t.Errorf("the freeze names %+v (%v), the reply %q", latches, err, rep.NodeConflicts[0].PreservedAtPath)
	}
}

// TestAConflictGoesPastAnOldFileInTheWay pins that a conflict takes another run
// folder where the one of this run has a file in the place of a folder.
func TestAConflictGoesPastAnOldFileInTheWay(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.writeOnHub(t, hubEdit)
	p.indexHub(t)
	p.oldCopies(t, ConflictsDirName, filepath.Dir(droppedPath))

	rep := p.send(t, thirdVersion)

	p.requireOldCopies(t, ConflictsDirName, filepath.Dir(droppedPath))
	p.requireConflict(t, rep, thirdVersion, hubEdit)
	p.requireNamed(t, droppedPath)
}

// TestAFileForTheConflictsFolderEndsTheSync pins that the search for a free
// place ends where there is none.
func TestAFileForTheConflictsFolderEndsTheSync(t *testing.T) {
	p := newDroppedPair(t)
	p.send(t, firstVersion)
	p.writeOnHub(t, hubEdit)
	p.indexHub(t)
	writeTree(t, p.hubVol.Path, ConflictsDirName, "not a folder")
	p.edit(t, thirdVersion)

	rep, err := p.push()

	if err == nil && rep.Status == store.RunStatusSuccess {
		t.Error("the sync succeeded without a place for the conflict")
	}
	p.requireHubHolds(t, hubEdit)
}
