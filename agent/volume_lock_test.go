package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// freeFolderLocks does what the end of a killed agent's process does to its
// folder locks.
func (s *Server) freeFolderLocks() {
	for volumeID := range s.router.locks {
		s.router.releaseVolumeLock(volumeID)
	}
}

func (f *preStageFixture) index(kind string) error {
	_, err := index.Index(context.Background(), f.store, f.vol.Path, index.Options{Name: f.vol.Name, Kind: kind})
	return err
}

func (f *preStageFixture) runCount(t *testing.T) int {
	t.Helper()
	runs, err := f.store.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	return len(runs)
}

// TestAnIndexIsRefusedWhileASyncIsReceived pins that an index or audit started
// by hand, which shares only the database and the folder with the agent, records
// nothing during a received sync and names the run that holds the folder.
func TestAnIndexIsRefusedWhileASyncIsReceived(t *testing.T) {
	f := newPreStageFixture(t)
	left := f.begin(t)
	taken := f.begin(t)
	if left == taken {
		t.Fatal("the second sync reuses the first one's run")
	}
	before := f.runCount(t)

	for _, kind := range []string{store.RunKindIndex, store.RunKindAudit} {
		err := f.index(kind)
		want := fmt.Sprintf("`squirrel runs fail %d`", taken)
		if !errors.Is(err, store.ErrVolumeLocked) || !strings.Contains(err.Error(), "another machine") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v, want a refusal naming %s", kind, err, want)
		}
	}
	if _, err := index.Index(context.Background(), f.store, f.vol.Path, index.Options{Name: f.vol.Name, DryRun: true}); err != nil {
		t.Errorf("dry run = %v, want it to read beside the sync", err)
	}
	if got := f.runCount(t); got != before {
		t.Errorf("runs = %d, want %d", got, before)
	}

	f.closeFailed(t, taken)
	if err := f.index(store.RunKindIndex); err != nil {
		t.Errorf("index after the sync = %v", err)
	}
}

// TestASyncIsRefusedWhileTheFolderIsIndexed pins the other direction.
func TestASyncIsRefusedWhileTheFolderIsIndexed(t *testing.T) {
	f := newPreStageFixture(t)
	lock, err := f.store.LockVolume(f.volID)
	if err != nil {
		t.Fatal(err)
	}
	code, body := call(t, f.srv, "/v1/sync/begin", syncproto.BeginRequest{
		Volume: f.vol.Name, InitiatorNodeName: "peerA", InitiatorRunID: 100,
	})
	if code != http.StatusConflict || !strings.Contains(body, "sync") || !strings.Contains(body, "index") {
		t.Errorf("begin = %d (%s), want 409 naming a sync and an index", code, body)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	f.closeFailed(t, f.begin(t))
	f.requireFolderFree(t)
}
