package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// TestAHubEditBeforeADroppedSyncEndsIsAConflict pins that an edit on the hub,
// made before the next sync ends the dropped one, is kept as a conflict, also
// when the dropped sync was the pair's first.
func TestAHubEditBeforeADroppedSyncEndsIsAConflict(t *testing.T) {
	const onHub, next = "edited on the hub", "third version"
	for name, finishedBefore := range map[string]bool{"after a finished sync": true, "in the first sync": false} {
		t.Run(name, func(t *testing.T) {
			p := newDroppedPair(t)
			if finishedBefore {
				p.send(t, firstVersion)
			}
			p.sendAndKill(t, secondVersion)
			p.writeOnHub(t, onHub)
			p.edit(t, next)

			rep, err := p.push()
			if err != nil {
				t.Fatal(err)
			}
			p.requireConflict(t, rep, next, onHub)
		})
	}
}

// TestAnEditOfACopiedFileBeforeItsSyncEndsIsAConflict pins the same for a file
// the hub made itself, from content it held at another path.
func TestAnEditOfACopiedFileBeforeItsSyncEndsIsAConflict(t *testing.T) {
	ctx := context.Background()
	f := newPreStageFixture(t)
	f.seedIndexedFile(t, ctx, "original.md", []byte(firstVersion))
	sess := f.newSession()
	sess.dedupStrategy = syncproto.DedupStrategyCopy
	plan, err := f.planOne(sess, "copy.md", firstVersion)
	if err != nil || plan.Dispositions[0].Disposition != syncproto.DispositionCopyFromExisting {
		t.Fatalf("plan = (%+v, %v), want a copy", plan.Dispositions, err)
	}
	if err := os.WriteFile(filepath.Join(f.vol.Path, "copy.md"), []byte("edited on the hub"), 0o644); err != nil {
		t.Fatal(err)
	}

	committed, err := f.router.closeSession(ctx, sess, store.RunStatusFailed, nil)
	if err != nil || committed != 0 {
		t.Fatalf("close = (%d, %v), want no file counted as written", committed, err)
	}

	next, err := f.planOne(f.freshSession(t, syncproto.ProtocolVersionContested), "copy.md", secondVersion)
	if err != nil || next.Dispositions[0].Disposition != syncproto.DispositionConflict {
		t.Fatalf("plan = (%+v, %v), want a conflict", next.Dispositions, err)
	}
}
