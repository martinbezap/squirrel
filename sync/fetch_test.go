package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// TestNewFilesReachEveryMachine: each of two machines adds a file, and after a
// sync each both have both. Their next syncs end as success, and a file deleted
// on one of them stays deleted there.
func TestNewFilesReachEveryMachine(t *testing.T) {
	f := newFleet(t)
	laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
	laptop.write(t, "cat.jpg", "a cat")
	desktop.write(t, "trips/2026/dog.jpg", "a dog")

	laptop.syncs(t)
	if rep := desktop.syncs(t); !slices.Equal(rep.Fetch.Taken, []string{"cat.jpg"}) || rep.Fetch.Bytes != 5 {
		t.Errorf("the desktop fetched %+v, want cat.jpg", rep.Fetch)
	}
	if rep := laptop.syncs(t); !slices.Equal(rep.Fetch.Taken, []string{"trips/2026/dog.jpg"}) {
		t.Errorf("the laptop fetched %+v, want dog.jpg", rep.Fetch)
	}
	both := map[string]string{"cat.jpg": "a cat", "trips/2026/dog.jpg": "a dog"}
	for _, m := range []*machine{laptop, desktop, f.hub} {
		m.requireFiles(t, both)
	}
	for _, m := range []*machine{laptop, desktop} {
		if rep := m.syncs(t); len(rep.Fetch.Taken) != 0 {
			t.Errorf("a later sync fetched %v", rep.Fetch.Taken)
		}
	}

	laptop.remove(t, "cat.jpg")
	laptop.syncs(t)
	laptop.syncs(t)
	laptop.requireFiles(t, map[string]string{"trips/2026/dog.jpg": "a dog"})
}

// TestAFetchedFileThatLeavesStaysAway: a fetched file that is deleted or renamed
// before any index run of its own does not come back at its old name.
func TestAFetchedFileThatLeavesStaysAway(t *testing.T) {
	for name, c := range map[string]struct {
		leave func(t *testing.T, m *machine)
		want  map[string]string
	}{
		"deleted": {func(t *testing.T, m *machine) { m.remove(t, "trips/dog.jpg") }, map[string]string{}},
		"renamed": {func(t *testing.T, m *machine) {
			if err := os.Rename(m.path("trips/dog.jpg"), m.path("trips/hound.jpg")); err != nil {
				t.Fatal(err)
			}
		}, map[string]string{"trips/hound.jpg": "a dog"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			laptop := newMachine(t, f, "laptop")
			f.hub.adds(t, "trips/dog.jpg", "a dog")
			if rep := laptop.syncs(t); !slices.Equal(rep.Fetch.Taken, []string{"trips/dog.jpg"}) {
				t.Fatalf("fetch = %+v", rep.Fetch)
			}
			c.leave(t, laptop)
			for range 2 {
				laptop.syncs(t)
				laptop.requireFiles(t, c.want)
			}
		})
	}
}

// TestASyncSaysWhatItCouldNotList: where the index run after a fetch is refused,
// the sync stands and its report says that the new files are not listed.
func TestASyncSaysWhatItCouldNotList(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "dog.jpg", "a dog")
	var folder io.Closer
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/sync/close" {
			var err error
			if folder, err = laptop.store.LockVolume(laptop.volumeID(t)); err != nil {
				t.Errorf("take the folder: %v", err)
			}
		}
		return false
	}

	rep := laptop.sync(t, Options{})

	if rep.Status != store.RunStatusSuccess || !strings.Contains(rep.Fetch.Unlisted, "in use") || !strings.Contains(rep.WhyPartial(), rep.Fetch.Unlisted) {
		t.Errorf("sync ended %q with %+v (%s), want success and the reason", rep.Status, rep.Fetch, rep.WhyPartial())
	}
	if err := folder.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestAnUnreadableFileKeepsNoneUnlisted: an index run that can't read some other
// file lists the fetched ones all the same, and the sync has nothing to say.
func TestAnUnreadableFileKeepsNoneUnlisted(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "dog.jpg", "a dog")
	laptop.write(t, "locked.txt", "mine")
	if err := os.Chmod(laptop.path("locked.txt"), 0); err != nil {
		t.Fatal(err)
	}
	if rep := laptop.sync(t, Options{}); len(rep.Fetch.Taken) != 1 || rep.Fetch.Unlisted != "" {
		t.Errorf("fetch = %+v, want dog.jpg taken and listed", rep.Fetch)
	}
	if rows, err := laptop.store.ListHistoryByPath(context.Background(), laptop.volumeID(t), "dog.jpg"); err != nil || len(rows) != 1 {
		t.Errorf("rows of dog.jpg = %+v, %v", rows, err)
	}
}

func TestAFetchedFileKeepsItsTime(t *testing.T) {
	f := newFleet(t)
	laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.syncs(t)
	want, err := os.Stat(laptop.path("cat.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Stat(desktop.path("cat.jpg")); err != nil || !got.ModTime().Equal(want.ModTime()) {
		t.Errorf("the fetched file = (%v, %v), want the time %v", got, err, want.ModTime())
	}
}

// TestFetchLeavesAPathTheIndexKnows: a path with a row of any status is no new
// one.
func TestFetchLeavesAPathTheIndexKnows(t *testing.T) {
	ctx := context.Background()
	for status, lose := range map[string]func(t *testing.T, m *machine){
		store.StatusMissing: func(t *testing.T, m *machine) {
			m.remove(t, "cat.jpg")
			m.index(t)
		},
		store.StatusOffloaded: func(t *testing.T, m *machine) {
			if got := m.offloads(t, false, "cat.jpg"); got["cat.jpg"] != "offloaded" {
				t.Fatalf("offload = %v", got)
			}
		},
		store.StatusSuperseded: func(t *testing.T, m *machine) {
			m.remove(t, "cat.jpg")
			runID, err := m.store.BeginIndexRun(ctx, m.volumeID(t), false)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.store.SupersedeLivePath(ctx, m.volumeID(t), runID, "cat.jpg"); err != nil {
				t.Fatal(err)
			}
			if err := m.store.FinishRun(ctx, runID, store.RunStatusSuccess, "", 0); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(status, func(t *testing.T) {
			f := newFleet(t)
			laptop := newMachine(t, f, "laptop")
			laptop.adds(t, "cat.jpg", "a cat")
			laptop.syncs(t)
			lose(t, laptop)
			rows, err := laptop.store.ListHistoryByPath(ctx, laptop.volumeID(t), "cat.jpg")
			if err != nil || len(rows) != 1 || rows[0].Status != status {
				t.Fatalf("rows = %+v, %v, want one that is %s", rows, err, status)
			}
			f.hub.adds(t, "dog.jpg", "a dog")

			rep := laptop.sync(t, Options{})

			if !slices.Equal(rep.Fetch.Taken, []string{"dog.jpg"}) || len(rep.Fetch.Left)+len(rep.Fetch.Failed) != 0 {
				t.Errorf("fetch = %+v, want dog.jpg alone", rep.Fetch)
			}
			laptop.requireFiles(t, map[string]string{"dog.jpg": "a dog"})
		})
	}
}

// TestFetchLeavesOffloadedContent: what the machine freed at one path does not
// come back at another.
func TestFetchLeavesOffloadedContent(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	laptop.adds(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	if got := laptop.offloads(t, false, "cat.jpg"); got["cat.jpg"] != "offloaded" {
		t.Fatalf("offload = %v", got)
	}
	f.hub.adds(t, "album/cat.jpg", "a cat")

	rep := laptop.sync(t, Options{})

	if len(rep.Fetch.Left) != 1 || rep.Fetch.Left[0].Object != "album/cat.jpg" || rep.Status != store.RunStatusSuccess {
		t.Errorf("sync ended %q with %+v, want album/cat.jpg left", rep.Status, rep.Fetch)
	}
	laptop.requireFiles(t, map[string]string{})
}

// TestFetchLeavesATakenName: a file no index run has listed, a name in another
// spelling and a folder that is a link or a file each keep the hub's file away.
func TestFetchLeavesATakenName(t *testing.T) {
	const accented, composed = "cafe\u0301.jpg", "caf\u00e9.jpg"
	cases := map[string]struct {
		hub  string
		here func(t *testing.T, m *machine)
		why  string
	}{
		"a file not indexed yet": {"cat.jpg", func(t *testing.T, m *machine) { m.write(t, "cat.jpg", "mine") }, "something is already here"},
		"another case":           {"cat.jpg", func(t *testing.T, m *machine) { m.adds(t, "Cat.JPG", "mine") }, `"Cat.JPG" is already here`},
		"another normal form":    {composed, func(t *testing.T, m *machine) { m.adds(t, accented, "mine") }, "is already here"},
		"a folder in its place":  {"cat.jpg", func(t *testing.T, m *machine) { m.write(t, "cat.jpg/mine", "mine") }, "something is already here"},
		"a folder in another case": {"trips/cat.jpg", func(t *testing.T, m *machine) { m.write(t, "Trips/mine", "mine") },
			`the folder is spelled "Trips" here`},
		"a file for a folder": {"trips/cat.jpg", func(t *testing.T, m *machine) { m.write(t, "trips", "mine") }, "trips is no folder here"},
		"a link for a folder": {"trips/cat.jpg", func(t *testing.T, m *machine) {
			elsewhere := t.TempDir()
			t.Cleanup(func() {
				if left, err := os.ReadDir(elsewhere); err != nil || len(left) != 0 {
					t.Errorf("behind the link: %v, %v", left, err)
				}
			})
			if err := os.Symlink(elsewhere, m.path("trips")); err != nil {
				t.Fatal(err)
			}
		}, "trips is no folder here"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			laptop := newMachine(t, f, "laptop")
			f.hub.adds(t, c.hub, "the hub's")
			c.here(t, laptop)

			rep := laptop.sync(t, Options{})

			left := rep.Fetch.Left
			if len(left) != 1 || left[0].Object != c.hub || !strings.Contains(left[0].Message, c.why) {
				t.Errorf("left = %q, want %s because %s", left, c.hub, c.why)
			}
			if len(rep.Fetch.Taken)+len(rep.Fetch.Failed) != 0 {
				t.Errorf("fetch = %+v, want nothing taken and nothing failed", rep.Fetch)
			}
		})
	}
}

// TestFetchTakesOneOfTwoSpellings: two files of the hub that share a name on a
// disk which ignores case bring one file, and the other is named.
func TestFetchTakesOneOfTwoSpellings(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "a.jpg", "one")
	f.hub.adds(t, "b.jpg", "two")
	f.intercept = f.changeFiles(t, func(resp *syncproto.FilesResponse) {
		for i := range resp.Files {
			if resp.Files[i].Path == "b.jpg" {
				resp.Files[i].Path = "A.JPG"
			}
		}
	})
	rep := laptop.sync(t, Options{})
	if len(rep.Fetch.Taken) != 1 || len(rep.Fetch.Left) != 1 || len(rep.Fetch.Failed) != 0 {
		t.Errorf("fetch = %+v, want one taken and one left", rep.Fetch)
	}
}

// changeFiles is an interceptor that alters the hub's answers to files requests.
func (f *fleet) changeFiles(t *testing.T, change func(*syncproto.FilesResponse)) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/files" {
			return false
		}
		rec := httptest.NewRecorder()
		f.server.ServeHTTP(rec, r)
		var resp syncproto.FilesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Errorf("files = %d %s", rec.Code, rec.Body)
		}
		change(&resp)
		_ = json.NewEncoder(w).Encode(resp)
		return true
	}
}

// TestFetchRefusesAPathOutsideTheFolder: a hub can name no path beyond the
// folder and none that squirrel keeps for itself.
func TestFetchRefusesAPathOutsideTheFolder(t *testing.T) {
	bad := []string{"../out.jpg", "/out.jpg", "a/../../out.jpg", ".squirrel-history/run-1/x", ".SQUIRREL-volume", ".squirrel-volume", "a//b", "a\x00b", ""}
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "cat.jpg", "a cat")
	f.intercept = f.changeFiles(t, func(resp *syncproto.FilesResponse) {
		for _, p := range bad {
			e := resp.Files[0]
			e.Path = p
			resp.Files = append(resp.Files, e)
		}
	})
	marker, err := os.ReadFile(laptop.path(".squirrel-volume"))
	if err != nil {
		t.Fatal(err)
	}

	rep := laptop.sync(t, Options{})

	var left []string
	for _, l := range rep.Fetch.Left {
		left = append(left, l.Object)
	}
	if !slices.Equal(left, bad) || !slices.Equal(rep.Fetch.Taken, []string{"cat.jpg"}) || len(rep.Fetch.Failed) != 0 {
		t.Errorf("fetch = %+v, want %q left", rep.Fetch, bad)
	}
	laptop.requireFiles(t, map[string]string{"cat.jpg": "a cat"})
	if after, err := os.ReadFile(laptop.path(".squirrel-volume")); err != nil || !bytes.Equal(after, marker) {
		t.Errorf("the marker = %q, %v", after, err)
	}
	if _, err := os.Lstat(laptop.path("../out.jpg")); !os.IsNotExist(err) {
		t.Errorf("beside the folder: %v", err)
	}
}

func TestFetchNeverWalksIntoAnUnsafeFolder(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "cat.jpg", "a cat")
	asked := 0
	f.intercept = f.changeFiles(t, func(resp *syncproto.FilesResponse) {
		if asked++; asked > 1 {
			return
		}
		for _, name := range []string{"..", "a/b", ".squirrel-history", ""} {
			resp.Folders[0].Children = append(resp.Folders[0].Children, syncproto.ChildDigest{Name: name})
		}
	})
	rep := laptop.sync(t, Options{})
	if asked != 1 || len(rep.Fetch.Failed) != 0 {
		t.Errorf("%d files requests, fetch = %+v, want the root folder's alone", asked, rep.Fetch)
	}
}

// TestAFailedFetchDoesNotStopThePush: what goes wrong while fetching costs the
// files it hits. The push goes on, both runs end partial, and the next sync
// brings the rest.
func TestAFailedFetchDoesNotStopThePush(t *testing.T) {
	wrongHash := func(w http.ResponseWriter, r *http.Request, f *fleet) bool {
		var req syncproto.FetchRequest
		body := new(bytes.Buffer)
		if r.URL.Path != "/v1/sync/fetch" {
			return false
		}
		_, _ = body.ReadFrom(r.Body)
		if err := json.Unmarshal(body.Bytes(), &req); err != nil || req.Blake3Hex != blake3Hex("a dog") {
			r.Body = http.NoBody
			r = r.Clone(r.Context())
			r.Body = readCloser{body}
			f.server.ServeHTTP(w, r)
			return true
		}
		_, _ = w.Write([]byte("no dog"))
		return true
	}
	cases := map[string]struct {
		break_ func(http.ResponseWriter, *http.Request, *fleet) bool
		taken  []string
		failed string
	}{
		"the list can't be read": {func(w http.ResponseWriter, r *http.Request, _ *fleet) bool {
			if r.URL.Path != "/v1/sync/files" {
				return false
			}
			http.Error(w, "out of order", http.StatusInternalServerError)
			return true
		}, nil, ""},
		"one file has other bytes": {wrongHash, []string{"ant.jpg", "eel.jpg"}, "dog.jpg"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			laptop := newMachine(t, f, "laptop")
			for rel, body := range map[string]string{"ant.jpg": "an ant", "dog.jpg": "a dog", "eel.jpg": "an eel"} {
				f.hub.write(t, rel, body)
			}
			f.hub.index(t)
			laptop.adds(t, "cat.jpg", "a cat")
			f.intercept = func(w http.ResponseWriter, r *http.Request) bool { return c.break_(w, r, f) }

			rep := laptop.sync(t, Options{})

			if !slices.Equal(rep.Fetch.Taken, c.taken) || len(rep.Fetch.Failed) != 1 || rep.Fetch.Failed[0].Object != c.failed {
				t.Errorf("fetch = %+v, want %v taken and %q failed", rep.Fetch, c.taken, c.failed)
			}
			if got, err := os.ReadFile(f.hub.path("cat.jpg")); err != nil || string(got) != "a cat" {
				t.Errorf("the hub's cat.jpg = %q, %v", got, err)
			}
			sent, received := laptop.lastRun(t, false), f.hub.lastRun(t, true)
			if rep.Status != store.RunStatusPartial || sent.Status != store.RunStatusPartial || received.Status != store.RunStatusPartial {
				t.Errorf("the runs ended %q and %q, want partial", sent.Status, received.Status)
			}
			if !strings.Contains(sent.Error.String, "1 fetch(es) from hub failed") {
				t.Errorf("the run says %q", sent.Error.String)
			}
			if left, err := filesNamed(laptop.vol.Path, "restore"); err != nil || len(left) != 0 {
				t.Errorf("staging files left: %v, %v", left, err)
			}

			f.intercept = nil
			laptop.syncs(t)
			laptop.requireFiles(t, map[string]string{"ant.jpg": "an ant", "cat.jpg": "a cat", "dog.jpg": "a dog", "eel.jpg": "an eel"})
		})
	}
}

// TestAFetchThatIsCutGoesOnLater: the files that came before the cut are whole,
// the one it hit is not there at all, and the next sync brings it.
func TestAFetchThatIsCutGoesOnLater(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	want := map[string]string{"ant.jpg": "an ant", "dog.jpg": "a dog", "eel.jpg": "an eel"}
	for rel, body := range want {
		f.hub.write(t, rel, body)
	}
	f.hub.index(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fetches := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/sync/fetch" {
			return false
		}
		if fetches++; fetches < 2 {
			return false
		}
		_, _ = w.Write([]byte("a"))
		_ = http.NewResponseController(w).Flush()
		cancel()
		return true
	}

	if _, err := SyncNode(ctx, laptop.store, laptop.vol, f.node, Options{}); err == nil {
		t.Error("the sync that was cut reports no error")
	}

	laptop.requireFiles(t, map[string]string{"ant.jpg": "an ant"})
	f.intercept = nil
	if rep := laptop.syncs(t); len(rep.Fetch.Taken) != 2 {
		t.Errorf("the next sync fetched %v, want the two others", rep.Fetch.Taken)
	}
	laptop.requireFiles(t, want)
}

type readCloser struct{ *bytes.Buffer }

func (readCloser) Close() error { return nil }

func filesNamed(dir, part string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if strings.Contains(e.Name(), part) {
			out = append(out, e.Name())
		}
	}
	return out, err
}

// TestAFetchWritesNothingIntoTheIndex: when the push begins, the index holds
// what it held before the sync, and the row of the sync's own run.
func TestAFetchWritesNothingIntoTheIndex(t *testing.T) {
	f := newFleet(t)
	laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
	laptop.adds(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	desktop.adds(t, "trips/dog.jpg", "a dog")
	desktop.syncs(t)
	before := laptop.rows(t)
	var atBegin map[string][]string
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/sync/begin" {
			atBegin = laptop.rows(t)
		}
		return false
	}

	if rep := laptop.sync(t, Options{}); len(rep.Fetch.Taken) != 1 {
		t.Fatalf("fetch = %+v, want dog.jpg", rep.Fetch)
	}

	for _, table := range slices.Sorted(maps.Keys(atBegin)) {
		got, want := atBegin[table], before[table]
		if table == "runs" {
			got = got[:len(got)-1]
		}
		if !slices.Equal(got, want) {
			t.Errorf("table %s changed:\n%s\nwas\n%s", table, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	if len(before["files"]) == 0 || len(before["destination_run_ids"]) == 0 {
		t.Errorf("the comparison covers %d files and %d vectors", len(before["files"]), len(before["destination_run_ids"]))
	}
}

// TestOffloadSeesNoFetch: at every stage, offload answers for a fetched file as
// it answers for the same file copied in by hand and indexed, and for the
// machine's other files as if nothing had been fetched.
func TestOffloadSeesNoFetch(t *testing.T) {
	paths := []string{"cat.jpg", "unsent.jpg", "dog.jpg"}
	build := func(t *testing.T, fetched bool) (m *machine, unlisted map[string]string) {
		f := newFleet(t)
		laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
		laptop.adds(t, "cat.jpg", "a cat")
		laptop.syncs(t)
		laptop.adds(t, "unsent.jpg", "not sent yet")
		desktop.adds(t, "dog.jpg", "a dog")
		desktop.syncs(t)
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/v1/sync/begin" {
				if !fetched {
					laptop.write(t, "dog.jpg", "a dog")
				}
				unlisted = laptop.offloads(t, true, paths...)
			}
			if r.URL.Path == "/v1/sync/begin" || !fetched && r.URL.Path == "/v1/sync/files" {
				http.Error(w, "gone", http.StatusBadGateway)
				return true
			}
			return false
		}
		if _, err := SyncNode(context.Background(), laptop.store, laptop.vol, f.node, Options{}); err == nil {
			t.Fatal("a sync went through without a session")
		}
		if !fetched {
			laptop.index(t)
		}
		f.intercept = nil
		return laptop, unlisted
	}
	compare := func(stage, dog string, got, want map[string]string) {
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: offload with a fetched file says %v, with a copied one %v", stage, got, want)
		}
		if !strings.HasPrefix(got["dog.jpg"], dog) {
			t.Errorf("%s: offload says %q of the fetched file, want %q", stage, got["dog.jpg"], dog)
		}
	}
	fetched, got := build(t, true)
	copied, want := build(t, false)
	compare("before the index run", "0 results", got, want)
	compare("after the index run", "kept", fetched.offloads(t, true, paths...), copied.offloads(t, true, paths...))
	fetched.sync(t, Options{})
	copied.sync(t, Options{})
	compare("after a push", "offloaded", fetched.offloads(t, true, paths...), copied.offloads(t, true, paths...))
}

// TestAnIndexRunDuringASyncFreesNothing: a fetched file that an index run lists
// while the sync still pushes stays until a push that starts after that run.
func TestAnIndexRunDuringASyncFreesNothing(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	laptop.adds(t, "cat.jpg", "a cat")
	f.hub.adds(t, "dog.jpg", "a dog")
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/sync/begin" {
			laptop.index(t)
		}
		return false
	}
	if rep := laptop.sync(t, Options{}); rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync ended %q", rep.Status)
	}
	if got := laptop.offloads(t, true, "dog.jpg")["dog.jpg"]; !strings.HasPrefix(got, "kept") {
		t.Errorf("offload says %q of a file listed during the push", got)
	}
}

// TestAFetchStopsForOthers: where something else keeps writing the folder or
// frees files in it, the sync fetches nothing, says why, and pushes.
func TestAFetchStopsForOthers(t *testing.T) {
	setFolderWait(t, 0)
	for name, hold := range map[string]func(*store.Store, int64) (io.Closer, error){
		"an index run": (*store.Store).LockVolume,
		"an offload":   (*store.Store).LockOffload,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			laptop := newMachine(t, f, "laptop")
			f.hub.adds(t, "dog.jpg", "a dog")
			laptop.adds(t, "cat.jpg", "a cat")
			lock, err := hold(laptop.store, laptop.volumeID(t))
			if err != nil {
				t.Fatal(err)
			}

			rep := laptop.sync(t, Options{})

			if rep.Fetch.Stopped == "" || len(rep.Fetch.Failed) != 0 || rep.Status != store.RunStatusSuccess {
				t.Errorf("sync ended %q with %+v, want success and a fetch that stopped", rep.Status, rep.Fetch)
			}
			laptop.requireFiles(t, map[string]string{"cat.jpg": "a cat"})
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			if rep := laptop.syncs(t); !slices.Equal(rep.Fetch.Taken, []string{"dog.jpg"}) {
				t.Errorf("the next sync fetched %+v", rep.Fetch)
			}
			for _, take := range []func(*store.Store, int64) (io.Closer, error){(*store.Store).LockVolume, (*store.Store).LockOffload} {
				unlock, err := take(laptop.store, laptop.volumeID(t))
				if err != nil {
					t.Fatalf("the folder after the sync: %v", err)
				}
				_ = unlock.Close()
			}
		})
	}
}

func setFolderWait(t *testing.T, wait time.Duration) {
	before := folderWait
	folderWait = wait
	t.Cleanup(func() { folderWait = before })
}

// duringFetches runs then for each download of a file, while it is under way.
func (f *fleet) duringFetches(then func()) {
	f.intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/sync/fetch" {
			then()
		}
		return false
	}
}

// TestAnIndexRunFitsIntoAFetch: a fetch that takes long keeps no index run and
// no other writer out of the folder while a file comes over the network.
func TestAnIndexRunFitsIntoAFetch(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "trips/ant.jpg", "an ant")
	f.hub.adds(t, "trips/dog.jpg", "a dog")
	f.duringFetches(func() { laptop.index(t) })

	rep := laptop.syncs(t)

	if len(rep.Fetch.Taken) != 2 {
		t.Errorf("fetch = %+v, want both files", rep.Fetch)
	}
	laptop.requireFiles(t, map[string]string{"trips/ant.jpg": "an ant", "trips/dog.jpg": "a dog"})
}

// TestAFetchWaitsForAnIndexRun: an index run that starts during a fetch delays it
// and does not end it.
func TestAFetchWaitsForAnIndexRun(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "dog.jpg", "a dog")
	f.duringFetches(func() {
		lock, err := laptop.store.LockVolume(laptop.volumeID(t))
		if err != nil {
			t.Error(err)
			return
		}
		time.AfterFunc(300*time.Millisecond, func() { _ = lock.Close() })
	})
	if rep := laptop.syncs(t); len(rep.Fetch.Taken) != 1 || rep.Fetch.Stopped != "" {
		t.Errorf("fetch = %+v, want dog.jpg", rep.Fetch)
	}
}

// TestAFetchLeavesAPathListedMeanwhile: a path that an index run lists while its
// file is on the way is no new one any more.
func TestAFetchLeavesAPathListedMeanwhile(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "dog.jpg", "a dog")
	f.duringFetches(func() {
		laptop.adds(t, "dog.jpg", "mine")
		laptop.remove(t, "dog.jpg")
	})
	rep := laptop.sync(t, Options{})
	if len(rep.Fetch.Taken)+len(rep.Fetch.Failed) != 0 || len(rep.Fetch.Left) != 1 {
		t.Errorf("fetch = %+v, want dog.jpg left", rep.Fetch)
	}
	laptop.requireFiles(t, map[string]string{})
}

// TestTheFetchLeavesDSStore: the file in which a Mac keeps how it shows a folder
// stays each machine's own.
func TestTheFetchLeavesDSStore(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "trips/.DS_Store", "the hub's view")
	f.hub.adds(t, "trips/dog.jpg", "a dog")
	if rep := laptop.syncs(t); !slices.Equal(rep.Fetch.Taken, []string{"trips/dog.jpg"}) {
		t.Errorf("fetch = %+v, want dog.jpg alone", rep.Fetch)
	}
}

func TestADryRunListsWhatItWouldFetch(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	f.hub.adds(t, "dog.jpg", "a dog")
	laptop.adds(t, "cat.jpg", "a cat")

	rep := laptop.sync(t, Options{DryRun: true})

	if !slices.Equal(rep.Fetch.Taken, []string{"dog.jpg"}) || !rep.Fetch.DryRun {
		t.Errorf("fetch = %+v, want dog.jpg listed", rep.Fetch)
	}
	laptop.requireFiles(t, map[string]string{"cat.jpg": "a cat"})
	if run := laptop.lastRun(t, false); run.FileCount != 0 {
		t.Errorf("the dry run counts %d files", run.FileCount)
	}
}

// TestAnOldCopyLeavesTheNewerEdit: a machine that still has the version before
// an edit replaces nothing, and both runs say so. Once it holds the edit too,
// its sync ends as success.
func TestAnOldCopyLeavesTheNewerEdit(t *testing.T) {
	f := newFleet(t)
	laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
	laptop.adds(t, "report.txt", "draft")
	laptop.syncs(t)
	desktop.syncs(t)
	desktop.syncs(t)
	laptop.adds(t, "report.txt", "final, edited")
	laptop.syncs(t)

	desktop.adds(t, "new.txt", "also new")
	rep := desktop.sync(t, Options{})

	if !slices.Equal(rep.NodeBehind, []string{"report.txt"}) || len(rep.NodeConflicts) != 0 {
		t.Errorf("behind = %v, conflicts = %v, want report.txt behind", rep.NodeBehind, rep.NodeConflicts)
	}
	sent, received := desktop.lastRun(t, false), f.hub.lastRun(t, true)
	if sent.Status != store.RunStatusPartial || received.Status != store.RunStatusPartial {
		t.Errorf("the runs ended %q and %q, want partial", sent.Status, received.Status)
	}
	if want := "hub has a newer version of 1 file(s), such as"; !strings.Contains(sent.Error.String, want) {
		t.Errorf("the run says %q, want %q", sent.Error.String, want)
	}
	f.hub.requireFiles(t, map[string]string{"report.txt": "final, edited", "new.txt": "also new", ".squirrel-history/run-5/report.txt": "draft"})
	desktop.requireFiles(t, map[string]string{"report.txt": "draft", "new.txt": "also new"})
	if got := desktop.offloads(t, true, "report.txt")["report.txt"]; !strings.HasPrefix(got, "kept") {
		t.Errorf("offload of the old copy = %q", got)
	}

	desktop.write(t, "report.txt", "final, edited")
	desktop.syncs(t)
}

// TestAnEditThatKeepsTheTimeIsNewer: files with a fixed time, such as those of a
// package, get a newer version under the time of the old one. The machine with
// the old copy is behind.
func TestAnEditThatKeepsTheTimeIsNewer(t *testing.T) {
	f := newFleet(t)
	laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
	fixed := time.Date(1985, 10, 26, 8, 15, 0, 0, time.UTC)
	writes := func(body string) {
		laptop.write(t, "package.json", body)
		if err := os.Chtimes(laptop.path("package.json"), fixed, fixed); err != nil {
			t.Fatal(err)
		}
		laptop.syncs(t)
	}
	writes("version 9")
	desktop.syncs(t)
	writes("version 10")

	rep := desktop.sync(t, Options{})

	if !slices.Equal(rep.NodeBehind, []string{"package.json"}) || len(rep.NodeConflicts) != 0 {
		t.Errorf("behind = %q, conflicts = %+v, want package.json behind", rep.NodeBehind, rep.NodeConflicts)
	}
	if got, err := os.ReadFile(f.hub.path("package.json")); err != nil || string(got) != "version 10" {
		t.Errorf("the hub's file = %q, %v, want the newer version", got, err)
	}
}

// TestAnOldCopyMovesNothingOutOfItsWay: what took the place of a file since, a
// folder at its name or a file at a folder above it, stays where a machine still
// sends the old file.
func TestAnOldCopyMovesNothingOutOfItsWay(t *testing.T) {
	for name, c := range map[string]struct{ old, now string }{
		"a file became a folder": {"talk.key", "talk.key/part1"},
		"a folder became a file": {"talks/a.key", "talks"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			laptop, desktop := newMachine(t, f, "laptop"), newMachine(t, f, "desktop")
			laptop.adds(t, c.old, "a talk")
			laptop.syncs(t)
			desktop.syncs(t)
			if err := os.RemoveAll(laptop.path(strings.Split(c.old, "/")[0])); err != nil {
				t.Fatal(err)
			}
			laptop.write(t, c.now, "the new talk")
			laptop.syncs(t)

			desktop.index(t)
			rep := desktop.sync(t, Options{})

			if !slices.Equal(rep.NodeBehind, []string{c.old}) || rep.Status != store.RunStatusPartial {
				t.Errorf("sync ended %q with %q behind, want partial and %s", rep.Status, rep.NodeBehind, c.old)
			}
			if got, err := os.ReadFile(f.hub.path(c.now)); err != nil || string(got) != "the new talk" {
				t.Errorf("the hub's %s = %q, %v", c.now, got, err)
			}
			if _, err := os.Lstat(f.hub.path(".squirrel-conflicts")); !os.IsNotExist(err) {
				t.Errorf("the folder for conflicts: %v, want none", err)
			}
		})
	}
}

// TestAMachineTurnsBackItsOwnFolder: the machine that put a folder where its
// file was can put the file back.
func TestAMachineTurnsBackItsOwnFolder(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	laptop.adds(t, "talk.key", "a talk")
	laptop.syncs(t)
	laptop.remove(t, "talk.key")
	laptop.write(t, "talk.key/part1", "the new talk")
	laptop.syncs(t)
	if err := os.RemoveAll(laptop.path("talk.key")); err != nil {
		t.Fatal(err)
	}
	laptop.write(t, "talk.key", "a talk")
	laptop.syncs(t)
	if got, err := os.ReadFile(f.hub.path("talk.key")); err != nil || string(got) != "a talk" {
		t.Errorf("the hub's talk.key = %q, %v", got, err)
	}
}

// TestAMachineTurnsBackItsOwnFile: the version it had before replaces the one it
// sent last.
func TestAMachineTurnsBackItsOwnFile(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	for _, body := range []string{"draft", "a longer draft", "draft"} {
		laptop.write(t, "report.txt", body)
		laptop.syncs(t)
		if got, err := os.ReadFile(f.hub.path("report.txt")); err != nil || string(got) != body {
			t.Errorf("the hub's file = %q, %v, want %q", got, err, body)
		}
	}
}

// TestTheFetchReadsOnlyFoldersThatDiffer: equal folders cost no request, and an
// offloaded file does not make its folder differ.
func TestTheFetchReadsOnlyFoldersThatDiffer(t *testing.T) {
	f := newFleet(t)
	laptop := newMachine(t, f, "laptop")
	for i := range 5 {
		laptop.write(t, fmt.Sprintf("folder-%d/inner/cat.jpg", i), fmt.Sprint("cat ", i))
	}
	laptop.write(t, "cat.jpg", "a cat")
	laptop.syncs(t)
	if got := laptop.offloads(t, false, "cat.jpg"); got["cat.jpg"] != "offloaded" {
		t.Fatalf("offload = %v", got)
	}
	f.hub.adds(t, "folder-3/inner/dog.jpg", "a dog")
	var folders, listed int
	f.intercept = f.changeFiles(t, func(resp *syncproto.FilesResponse) {
		folders += len(resp.Folders)
		listed += len(resp.Files)
	})

	rep := laptop.sync(t, Options{})

	if !slices.Equal(rep.Fetch.Taken, []string{"folder-3/inner/dog.jpg"}) {
		t.Errorf("fetch = %+v", rep.Fetch)
	}
	if folders != 3 || listed != 2 {
		t.Errorf("the hub described %d folders and %d files, want the 3 on the way and the 2 beside the new one", folders, listed)
	}
}
