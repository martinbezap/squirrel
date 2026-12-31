package sync

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/agent"
	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// restoreFleet is a pair whose three machines hold the same five files.
func restoreFleet(t *testing.T) (f *fleet, laptop, desktop *machine, want map[string]string) {
	t.Helper()
	f, laptop, desktop = pair(t)
	for i := range 4 {
		laptop.write(t, fmt.Sprintf("trip/%d.jpg", i), fmt.Sprintf("picture %d", i))
	}
	laptop.syncs(t)
	desktop.syncs(t)
	return f, laptop, desktop, laptop.visible(t)
}

// replaceDisk leaves the machine its index and an empty folder.
func (m *machine) replaceDisk(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(m.vol.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(m.vol.Path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// agentRuns indexes and syncs as the agent does, whatever becomes of it. It
// also runs beside a restore, in the hub's handler.
func (m *machine) agentRuns(t *testing.T) {
	t.Helper()
	if _, err := index.Index(context.Background(), m.store, m.vol.Path, index.Options{Name: "pics", Ignored: m.vol.Ignored}); err != nil {
		t.Errorf("index beside the restore: %v", err)
	}
	rep, err := SyncNode(context.Background(), m.store, m.vol, m.fleet.node, Options{})
	if err != nil {
		t.Errorf("sync beside the restore: %v", err)
	}
	if len(rep.Deletions.Sent) > 0 {
		t.Errorf("sync beside the restore sent the deletions %v", rep.Deletions.Sent)
	}
}

// atFetch runs happens before the hub answers the fetch which follows after
// others, and lets it decide whether that one and all later calls still get an
// answer.
func (f *fleet) atFetch(after int, happens func(r *http.Request) (cut bool)) {
	fetched, cut, running := 0, false, false
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !running && !cut && r.URL.Path == "/v1/sync/fetch" {
			if fetched == after {
				running = true
				cut = happens(r)
				running = false
			}
			fetched++
		}
		if cut && !running {
			http.Error(w, "connection lost", http.StatusBadGateway)
			return true
		}
		return false
	}
}

func (m *machine) requireWaiting(t *testing.T, want bool) {
	t.Helper()
	from, err := volmark.UnfinishedRestore(m.vol.Path)
	if err != nil {
		t.Fatal(err)
	}
	if (from != "") != want {
		t.Fatalf("the folder's restore is unfinished from %q, want unfinished %v", from, want)
	}
}

const killedRestoreOf = "SQUIRREL_TEST_KILLED_RESTORE"

// TestKilledRestoreProcess is the other process of the test below: it restores
// until it is killed.
func TestKilledRestoreProcess(t *testing.T) {
	args := strings.Split(os.Getenv(killedRestoreOf), "\n")
	if len(args) != 3 {
		t.Skip("runs as a child of TestARestoreThatBreaksOffDeletesNothing")
	}
	endpoint, err := url.Parse(args[2])
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("restoring")
	vol := &config.Volume{Name: "pics", Path: args[1]}
	node := &config.Node{Name: "hub", Endpoint: endpoint, Token: "test-token"}
	_, err = RestoreFromNode(t.Context(), openStoreWithName(t, args[0], "laptop"), vol, node, RestoreOptions{InPlace: true})
	t.Fatalf("the restore ended before the kill: %v", err)
}

// killedRestore restores in a second process and kills that one when it asks
// for the file which follows after others.
func (m *machine) killedRestore(t *testing.T, after int) {
	t.Helper()
	asked := make(chan struct{})
	m.fleet.atFetch(after, func(r *http.Request) bool {
		close(asked)
		// The server notices a gone caller once the request is read.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return true
	})
	child := exec.Command(os.Args[0], "-test.run=^TestKilledRestoreProcess$")
	child.Env = append(os.Environ(), killedRestoreOf+"="+m.store.Path()+"\n"+m.vol.Path+"\n"+m.fleet.node.Endpoint.String())
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		for lines := bufio.NewScanner(out); lines.Scan(); {
		}
		close(ended)
	}()
	select {
	case <-asked:
	case <-ended:
		t.Error("the restore ended before the kill")
	}
	_ = child.Process.Kill()
	<-ended
	_ = child.Wait()
}

// TestARestoreThatBreaksOffDeletesNothing: an index and a sync run while the
// restore stands still and again after it is gone, after none, one, some and all
// but one of the files. The same restore then brings back every file.
func TestARestoreThatBreaksOffDeletesNothing(t *testing.T) {
	ends := map[string]func(t *testing.T, m *machine, after int){
		"the connection breaks": func(t *testing.T, m *machine, after int) {
			m.fleet.atFetch(after, func(*http.Request) bool { m.agentRuns(t); return true })
			if rep, err := m.restores(t, RestoreOptions{}); err == nil && rep.Status == store.RunStatusSuccess {
				t.Fatal("the restore went through")
			}
		},
		"the restore is cancelled": func(t *testing.T, m *machine, after int) {
			ctx, cancel := context.WithCancel(t.Context())
			m.fleet.atFetch(after, func(*http.Request) bool { m.agentRuns(t); cancel(); return true })
			if _, err := RestoreFromNode(ctx, m.store, m.vol, m.fleet.node, RestoreOptions{InPlace: true}); err == nil {
				t.Fatal("the restore went through")
			}
		},
		"the restore is killed": func(t *testing.T, m *machine, after int) { m.killedRestore(t, after) },
	}
	for name, breakOff := range ends {
		for _, after := range []int{0, 1, 2, 4} {
			t.Run(fmt.Sprintf("%s after %d files", name, after), func(t *testing.T) {
				f, laptop, desktop, want := restoreFleet(t)
				laptop.replaceDisk(t)

				breakOff(t, laptop, after)
				f.intercept = nil
				if got := len(laptop.visible(t)); got != after {
					t.Fatalf("%d files arrived, want %d", got, after)
				}
				laptop.requireWaiting(t, true)
				laptop.agentRuns(t)
				desktop.syncs(t)
				if got := f.hub.visible(t); !maps.Equal(got, want) {
					t.Fatalf("the hub holds %q", got)
				}
				desktop.requireFiles(t, want)

				rep, err := laptop.restores(t, RestoreOptions{})
				if err != nil || rep.Status != store.RunStatusSuccess {
					t.Fatalf("restore again = %+v, %v", rep.Transfer, err)
				}
				laptop.requireWaiting(t, false)
				laptop.syncs(t)
				desktop.syncs(t)
				requireEverywhere(t, want, laptop, f.hub, desktop)
			})
		}
	}
}

// TestAgentRunsDuringARestore: the restore succeeds, and a deletion which the
// owner makes after it travels.
func TestAgentRunsDuringARestore(t *testing.T) {
	for _, after := range []int{0, 1, 2, 4} {
		t.Run(fmt.Sprintf("after %d files", after), func(t *testing.T) {
			f, laptop, desktop, want := restoreFleet(t)
			laptop.replaceDisk(t)
			f.atFetch(after, func(*http.Request) bool { laptop.agentRuns(t); return false })

			rep, err := laptop.restores(t, RestoreOptions{})

			if err != nil || rep.Status != store.RunStatusSuccess {
				t.Fatalf("restore = %+v, %v", rep.Transfer, err)
			}
			f.intercept = nil
			laptop.requireWaiting(t, false)
			laptop.syncs(t)
			desktop.syncs(t)
			requireEverywhere(t, want, laptop, f.hub, desktop)

			laptop.remove(t, "trip/1.jpg")
			laptop.syncs(t)
			desktop.syncs(t)
			delete(want, "trip/1.jpg")
			f.settledVisible(t, want, laptop, desktop)
		})
	}
}

// TestARestoreWithoutOneFileStopsWaiting: the hub lacks the file or has only a
// damaged copy. Nothing is deleted anywhere, and the desktop's copy comes back
// to the hub and from there to the laptop.
func TestARestoreWithoutOneFileStopsWaiting(t *testing.T) {
	const lost = "trip/2.jpg"
	for name, harm := range map[string]func(t *testing.T, hub *machine){
		"gone from the hub's disk": func(t *testing.T, hub *machine) { hub.remove(t, lost) },
		"known by the hub as gone": func(t *testing.T, hub *machine) { hub.remove(t, lost); hub.index(t) },
		"damaged on the hub":       func(t *testing.T, hub *machine) { hub.damage(t, lost) },
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop, want := restoreFleet(t)
			laptop.replaceDisk(t)
			harm(t, f.hub)

			rep, err := laptop.restores(t, RestoreOptions{})

			if err == nil && rep.Status == store.RunStatusSuccess {
				t.Fatal("the restore went through without the file")
			}
			laptop.requireWaiting(t, false)
			if said := strings.Join(rep.Warnings, "\n"); !strings.Contains(said, "no longer waits") || !strings.Contains(said, lost) {
				t.Errorf("warnings = %q", said)
			}
			laptop.index(t)
			if sync := laptop.sync(t, Options{}); len(sync.Deletions.Sent) != 0 {
				t.Errorf("sent the deletions %v", sync.Deletions.Sent)
			}
			desktop.requireFiles(t, want)

			f.hub.index(t)
			desktop.agentRuns(t)
			laptop.index(t)
			laptop.sync(t, Options{})
			laptop.syncs(t)
			desktop.syncs(t)
			requireEverywhere(t, want, laptop, f.hub, desktop)
		})
	}
}

// TestAFileSavedBesideAFailingRestoreDeletesNothing: the folder is new, and a
// program saves a file there which an index records before the restore breaks
// off with nothing restored.
func TestAFileSavedBesideAFailingRestoreDeletesNothing(t *testing.T) {
	f, laptop, desktop, want := restoreFleet(t)
	laptop.replaceDisk(t)
	f.atFetch(0, func(*http.Request) bool {
		laptop.write(t, "note.txt", "a note")
		laptop.agentRuns(t)
		return true
	})
	if _, err := laptop.restores(t, RestoreOptions{}); err == nil {
		t.Fatal("the restore went through")
	}
	f.intercept = nil

	laptop.agentRuns(t)
	desktop.syncs(t)

	want["note.txt"] = "a note"
	for name, m := range map[string]*machine{"hub": f.hub, "desktop": desktop} {
		if got := m.visible(t); !maps.Equal(got, want) {
			t.Errorf("the %s holds %q, want %q", name, got, want)
		}
	}
}

// unplug moves the machine's folder away and leaves an empty one in its place,
// as the mount point of an unmounted disk.
func (m *machine) unplug(t *testing.T) (plugIn func()) {
	t.Helper()
	away := m.vol.Path + ".away"
	err := os.Rename(m.vol.Path, away)
	if err == nil {
		err = os.Mkdir(m.vol.Path, 0o755)
	}
	if err != nil {
		t.Error(err)
	}
	return func() {
		err := os.Remove(m.vol.Path)
		if err == nil {
			err = os.Rename(away, m.vol.Path)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// forbid takes every permission from the files, until the returned function
// gives them back.
func (m *machine) forbid(t *testing.T, rels ...string) (allow func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	chmod := func(mode os.FileMode) {
		for _, rel := range rels {
			if err := os.Chmod(m.path(rel), mode); err != nil {
				t.Error(err)
			}
		}
	}
	chmod(0)
	return func() { chmod(0o644) }
}

// TestARestoreFromAHubThatCannotLookKeepsWaiting: the hub's disk isn't mounted,
// from the start or after some files, or it can't open several files in a row.
func TestARestoreFromAHubThatCannotLookKeepsWaiting(t *testing.T) {
	for name, c := range map[string]struct {
		after, arrive int
		harm          func(hub *machine, t *testing.T) (undo func())
	}{
		"the disk isn't mounted":           {0, 0, (*machine).unplug},
		"the disk goes away after 2 files": {2, 2, (*machine).unplug},
		"the hub can't open 3 files in a row": {0, 2, func(hub *machine, t *testing.T) func() {
			return hub.forbid(t, "trip/0.jpg", "trip/1.jpg", "trip/2.jpg")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f, laptop, desktop, want := restoreFleet(t)
			laptop.replaceDisk(t)
			var undo func()
			f.atFetch(c.after, func(*http.Request) bool { undo = c.harm(f.hub, t); return false })

			rep, err := laptop.restores(t, RestoreOptions{})

			if err == nil {
				t.Fatal("the restore went through")
			}
			if got := len(laptop.visible(t)); got != c.arrive {
				t.Errorf("%d files arrived, want %d: %+v", got, c.arrive, rep.Transfer.FailedFiles)
			}
			laptop.requireWaiting(t, true)
			f.intercept = nil
			undo()

			laptop.agentRuns(t)
			desktop.syncs(t)
			desktop.requireFiles(t, want)
			if rep, err := laptop.restores(t, RestoreOptions{}); err != nil {
				t.Fatalf("restore again = %+v, %v", rep.Transfer, err)
			}
			laptop.syncs(t)
			desktop.syncs(t)
			requireEverywhere(t, want, laptop, f.hub, desktop)
		})
	}
}

// TestARestoreThatNeverStartsNotesNothing: the hub is offline and the folder is
// gone, so there is no marker to note the restore in.
func TestARestoreThatNeverStartsNotesNothing(t *testing.T) {
	f, laptop, _, _ := restoreFleet(t)
	if err := os.RemoveAll(laptop.vol.Path); err != nil {
		t.Fatal(err)
	}
	f.refusing("/v1/sync/files", http.StatusBadGateway, false)

	rep, err := laptop.restores(t, RestoreOptions{})

	if err == nil || rep.UnfinishedRestore != "" {
		t.Errorf("restore = %v, unfinished from %q; want a failure which notes nothing", err, rep.UnfinishedRestore)
	}
}

// TestADeletionIsPassedOnAfterTheRestore: a deletion made on the hub reaches the
// laptop's second hub once the folder's restore is finished.
func TestADeletionIsPassedOnAfterTheRestore(t *testing.T) {
	f, laptop, _ := archivePair(t)
	further := newFleetOf(t, "further")
	further.hub.vol.Mode = archive
	onFurther := *laptop
	onFurther.fleet = further
	onFurther.syncs(t)
	if _, err := agent.Delete(context.Background(), f.hub.store, f.hub.vol, agent.DeleteOptions{Paths: []string{"plan.txt"}, Operator: "test"}); err != nil {
		t.Fatal(err)
	}
	laptop.syncs(t)
	note := func(from string) {
		if err := volmark.SetUnfinishedRestore(laptop.vol.Path, from); err != nil {
			t.Fatal(err)
		}
	}

	note("hub")
	if rep := onFurther.sync(t, Options{}); len(rep.Deletions.Sent) != 0 {
		t.Errorf("passed on %v while the folder waits", rep.Deletions.Sent)
	}
	further.hub.requireFiles(t, map[string]string{"plan.txt": "plan"})

	note("")
	if rep := onFurther.sync(t, Options{}); !slices.Equal(rep.Deletions.Sent, []string{"plan.txt"}) {
		t.Errorf("passed on %v afterwards, want plan.txt", rep.Deletions.Sent)
	}
}
