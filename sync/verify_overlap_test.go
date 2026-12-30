package sync

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// midReadContext runs during once, while the pass that carries it holds a
// stored copy open and is reading it.
type midReadContext struct {
	context.Context
	once   sync.Once
	during func()
}

func (c *midReadContext) Err() error {
	pcs := make([]uintptr, 8)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for more := true; more; {
		var frame runtime.Frame
		frame, more = frames.Next()
		if strings.HasSuffix(frame.Function, ".copyOutPrefix") || strings.HasSuffix(frame.Function, ".readStored") {
			c.once.Do(c.during)
		}
	}
	return c.Context.Err()
}

// overlapChecks checks dest and, while that check reads stored, makes stored
// unreadable and checks dest again. A second check that did not start runs
// after the first.
func overlapChecks(t *testing.T, s *store.Store, dest *config.Destination, stored string) {
	t.Helper()
	ran := false
	var second RemoteVerifyReport
	first := &midReadContext{Context: context.Background(), during: func() {
		ran = true
		unreadable(t, stored)
		second, _ = VerifyRemote(context.Background(), s, dest)
	}}
	if _, err := VerifyRemote(first, s, dest); err != nil {
		t.Fatalf("first check: %v", err)
	}
	if !ran {
		t.Fatalf("the first check never read %s", stored)
	}
	if second.RunID == 0 {
		if _, err := VerifyRemote(context.Background(), s, dest); err == nil {
			t.Fatal("the check after the first one read the unreadable copy")
		}
	}
}

// offloadKeeps offloads the whole volume and fails when a.txt left the disk.
func offloadKeeps(t *testing.T, s *store.Store, src string, dest *config.Destination) {
	t.Helper()
	rep, err := offload.Offload(context.Background(), s, src, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"."}, Require: []string{dest.Name}, RequireDests: declared(dest), Looks: takenAsRecorded(declared(dest)),
	})
	if err != nil {
		t.Fatalf("offload: %v", err)
	}
	if _, err := os.Stat(filepath.Join(src, "a.txt")); err != nil {
		t.Errorf("offload removed a.txt, whose copy has no proof: %+v", rep.Results)
	}
}

func TestOverlappingChecksKeepAnUnreadablePackedFile(t *testing.T) {
	for _, shape := range pendingShapes {
		t.Run(shape.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, "8B")
			f.write(t, "a.txt", shape.first)
			f.index(t)
			f.mustPush(t)
			if n := f.eligible(t); n != 1 {
				t.Fatalf("before the checks %d file(s) are safe, want 1", n)
			}
			overlapChecks(t, f.store, f.pair.Destination, f.artifactOf(t, shape.first))
			offloadKeeps(t, f.store, f.src, f.pair.Destination)
		})
	}
}

func TestOverlappingChecksKeepAnUnreadableMirrorFile(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	overlapChecks(t, f.store, f.pair.Destination, f.dest("a.txt"))
	offloadKeeps(t, f.store, f.src, f.pair.Destination)
}
