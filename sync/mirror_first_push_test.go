package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// TestMirrorRefusesATreeItHasNoRecordOf: a volume's first push to a native
// mirror refuses a volume directory that already holds files squirrel has
// no record of writing — a tree another tool wrote, or a mirror whose
// index is gone — and a dry run refuses the same, also after a reset of the
// destination, as the volume never synced there. Nothing moves. Another
// volume on the same root still starts fresh, and so does one whose
// directory holds only its marker and staging.
func TestMirrorRefusesATreeItHasNoRecordOf(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "alpha")
			f.index(t)
			if err := os.WriteFile(f.dest("a.txt"), []byte("written by another tool"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, dryRun := range []bool{true, false} {
				_, err := f.push(t, Options{DryRun: dryRun})
				if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "squirrel restore --whole-computer --from usb") {
					t.Fatalf("push (dry run %v) = %v, want a refusal pointing at restore --whole-computer", dryRun, err)
				}
			}
			if _, _, err := f.store.ResetDestination(t.Context(), "usb"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.push(t, Options{}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "squirrel restore --whole-computer --from usb") {
				t.Fatalf("push after a reset = %v, want the same refusal", err)
			}
			if f.readDest(t, "a.txt") != "written by another tool" {
				t.Fatal("the refused push moved the tree it found")
			}
			if _, err := os.Stat(f.dest(HistoryDirName)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the refused push displaced something: %v", err)
			}

			if err := os.Remove(f.dest("a.txt")); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(f.dest(StagingDirName+"/run-99"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.dest(StagingDirName+"/run-99/"+stagingKey("a.txt")), []byte("partial"), 0o644); err != nil {
				t.Fatal(err)
			}
			f.mustPush(t)
			f.checkInvariants(t, nil)
		})
	}
}

// TestMirrorRefusalNamesAWayOutBesideRecordedUploads: where the index already
// records uploads to the destination, a whole-computer restore from it installs that same
// index again, so the refusal names another root or an emptied folder.
func TestMirrorRefusalNamesAWayOutBesideRecordedUploads(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			docs := &config.Volume{Name: "docs", Path: t.TempDir()}
			if err := os.WriteFile(filepath.Join(docs.Path, "invoice.pdf"), []byte("paid"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := index.Index(t.Context(), f.store, docs.Path, index.Options{Name: docs.Name}); err != nil {
				t.Fatal(err)
			}
			if _, err := RunPair(t.Context(), f.store, nil, Pair{Volume: docs, Destination: f.pair.Destination}, Options{Init: true}); err != nil {
				t.Fatal(err)
			}
			f.write(t, "a.txt", "alpha")
			f.index(t)
			if err := os.WriteFile(f.dest("a.txt"), []byte("another machine's"), 0o644); err != nil {
				t.Fatal(err)
			}

			_, err := f.push(t, Options{})
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "squirrel sync pics --to <that destination> --init") {
				t.Fatalf("push = %v, want a refusal naming another destination", err)
			}
			if strings.Contains(err.Error(), "--whole-computer") {
				t.Fatalf("push = %v, want no mention of a whole-computer restore", err)
			}

			if err := os.Remove(f.dest("a.txt")); err != nil {
				t.Fatal(err)
			}
			f.mustPush(t)
		})
	}
}

// TestMirrorSecondVolumeStartsFreshBesideAnother: a volume's first push to
// a root that already holds another volume's mirror is no adoption: it
// starts fresh in its own directory.
func TestMirrorSecondVolumeStartsFreshBesideAnother(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	if err := os.MkdirAll(filepath.Join(f.dst, "docs", "2024"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := volmark.Write(filepath.Join(f.dst, "docs"), volmark.Marker{Volume: "docs"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dst, "docs", "2024", "invoice.pdf"), []byte("another volume's"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.mustPush(t)
	f.checkInvariants(t, nil)
}

// TestMirrorRetriesAFirstPushThatCrashed: a first push that died after
// committing some paths left records, so its retry is no adoption: it
// settles what the crash left and lands the rest.
func TestMirrorRetriesAFirstPushThatCrashed(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.write(t, "a.txt", "alpha")
			f.write(t, "b.txt", "beta")
			f.index(t)
			commits := 0
			if rep, err := f.pushCrashing(t, func(c transportCall) bool {
				if c.op == "rename" && strings.Contains(c.name, StagingDirName+"/run-") {
					commits++
				}
				return commits == 2
			}, crashAfter); !crashedOn(rep, err) {
				t.Fatalf("crashing first push = %v, want the injected crash", err)
			}
			f.mustPush(t)
			f.checkInvariants(t, nil)
		})
	}
}

// TestMirrorFirstPushSurvivesAPowerCutAtEveryCall: a first push displaces
// nothing, so only the flush after staging stands between a staged file's
// bytes and the rename that commits it. A power cut around any call, even
// one that keeps every name but loses the bytes no Flush covered, leaves
// every record vouching for its bytes, and the retry lands the rest.
func TestMirrorFirstPushSurvivesAPowerCutAtEveryCall(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			var rec *faultTransport
			if _, err := firstPushFixture(t, b).pushVia(t, Options{}, func(tr transport) transport {
				rec = &faultTransport{transport: tr}
				return rec
			}); err != nil {
				t.Fatal(err)
			}
			for i := range rec.calls {
				for _, cut := range powerCuts {
					t.Run(fmt.Sprintf("%03d-%s", i, cut.name), func(t *testing.T) {
						t.Parallel()
						f := firstPushFixture(t, b)
						if rep, err := f.pushCuttingPower(t, crashAtCall(i), cut.mode, cut.keep); !crashedOn(rep, err) {
							t.Fatalf("push cut short = %v, want the injected crash", err)
						}
						f.checkRecordsVouch(t)
						f.mustPush(t)
						f.checkInvariants(t, nil)
					})
				}
			}
		})
	}
}

// firstPushFixture is a fixture about to push three files for the first
// time, one path at a time.
func firstPushFixture(t *testing.T, b mirrorBackend) *mirrorFixture {
	t.Helper()
	f := setupMirrorFixtureOn(t, b)
	f.oneAtATime()
	f.write(t, "a.txt", "alpha")
	f.write(t, "b.txt", "beta")
	f.write(t, "d/c.txt", "gamma")
	f.index(t)
	return f
}

// TestMirrorLeavesAppleDoubleCompanionsToTheSystem: the "._X" files macOS
// keeps beside X on a disk without extended attributes are X's, not
// foreign: one beside the marker leaves a root empty, one beside a
// finished run's staging is not reported, and an index-less restore leaves
// them out, counted once, while an orphan with no X beside it is restored
// like any file no receipt names.
func TestMirrorLeavesAppleDoubleCompanionsToTheSystem(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			if err := os.WriteFile(f.dest("._"+volmark.MarkerName), []byte("attributes"), 0o644); err != nil {
				t.Fatal(err)
			}
			f.write(t, "a.txt", "alpha")
			f.index(t)
			first := f.mustPush(t)
			run := "run-" + strconv.FormatInt(first.RunID, 10)
			for _, rel := range []string{StagingDirName + "/._" + run, "._a.txt", "._" + HistoryDirName, "._orphan.txt"} {
				if err := os.WriteFile(f.dest(rel), []byte("attributes"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(f.dest(HistoryDirName), 0o755); err != nil {
				t.Fatal(err)
			}
			f.write(t, "b.txt", "beta")
			f.index(t)
			if rep := f.mustPush(t); warned(rep, "._"+run) {
				t.Fatalf("warnings = %v, want the companion of finished staging left alone", rep.Warnings)
			}

			to := t.TempDir()
			fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { fresh.Close() })
			rep, err := Restore(t.Context(), fresh, f.pair.Volume, f.pair.Destination, RestoreOptions{ToPath: to})
			if err != nil || rep.Status != store.RunStatusSuccess {
				t.Fatalf("restore: status=%q err=%v", rep.Status, err)
			}
			if !warned(rep, "3 AppleDouble file(s)") || !warned(rep, "1 file(s) on \"usb\" are named in no receipt") {
				t.Fatalf("warnings = %v, want three companions left out and the orphan restored unchecked", rep.Warnings)
			}
			for rel, want := range map[string]bool{"a.txt": true, "b.txt": true, "._orphan.txt": true, "._a.txt": false, "._" + HistoryDirName: false, "._" + volmark.MarkerName: false} {
				if _, err := os.Stat(filepath.Join(to, rel)); (err == nil) != want {
					t.Errorf("%s restored = %v, want %v", rel, err == nil, want)
				}
			}
		})
	}
}

// TestMarkerRefusalOfADestinationSyncedBefore: a destination the volume
// synced to before that has lost its root or its marker is refused as a
// disk that is most likely not mounted; the refusal does not steer toward
// --init, which would bootstrap an empty destination in its place.
func TestMarkerRefusalOfADestinationSyncedBefore(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	for _, gone := range []string{f.dest(volmark.MarkerName), f.dst} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
		_, err := f.push(t, Options{})
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "most likely not mounted") || strings.Contains(err.Error(), "re-run with --init") {
			t.Fatalf("push with %s gone = %v, want a refusal naming an unmounted disk", gone, err)
		}
	}
	if _, err := VerifyRemote(t.Context(), f.store, f.pair.Destination); err == nil || !strings.Contains(err.Error(), "may not be mounted") {
		t.Fatalf("verify with the root gone = %v, want it named as a disk that may not be mounted", err)
	}

	if _, _, err := f.store.ResetDestination(t.Context(), "usb"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.push(t, Options{}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "re-run with --init") {
		t.Fatalf("push of a reset destination = %v, want it to ask for --init", err)
	}
}

// TestMirrorRefusesATreeKeptAcrossAReset: a reset drops the records of a
// mirror's tree, so a push over the kept tree, receipts and all, refuses and
// adopts nothing. Once the tree is moved away, the push writes every file,
// also when it dies midway and is run again.
func TestMirrorRefusesATreeKeptAcrossAReset(t *testing.T) {
	for _, b := range mirrorBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupMirrorFixtureOn(t, b)
			f.oneAtATime()
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			if _, _, err := f.store.ResetDestination(context.Background(), "usb"); err != nil {
				t.Fatal(err)
			}
			f.write(t, "b.txt", "beta")
			f.index(t)

			for _, dryRun := range []bool{true, false} {
				_, err := f.push(t, Options{DryRun: dryRun})
				if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "was reset") || strings.Contains(err.Error(), "squirrel restore --whole-computer") {
					t.Fatalf("push over the kept tree (dry run %v) = %v, want the reset's refusal", dryRun, err)
				}
			}
			if _, err := os.Stat(f.dest("b.txt")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the refused push wrote b.txt: %v", err)
			}
			if len(f.rows(t)) != 0 {
				t.Fatalf("the refused push recorded %+v", f.rows(t))
			}

			f.moveAwayAllButTheMarker(t)
			if rep, err := f.pushCrashing(t, func(c transportCall) bool {
				return c.op == "rename" && strings.Contains(c.name, StagingDirName+"/run-")
			}, crashAfter); !crashedOn(rep, err) {
				t.Fatalf("crashing push = %v, want the injected crash", err)
			}
			f.mustPush(t)
			f.checkInvariants(t, nil)
		})
	}
}

// moveAwayAllButTheMarker empties the volume's directory on the destination
// into a directory beside the root.
func (f *mirrorFixture) moveAwayAllButTheMarker(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(f.dest(""))
	if err != nil {
		t.Fatal(err)
	}
	away := t.TempDir()
	for _, e := range entries {
		if e.Name() == volmark.MarkerName {
			continue
		}
		if err := os.Rename(f.dest(e.Name()), filepath.Join(away, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMirrorRetryOntoAWipedRootWritesEveryFileAgain: a mirror looks at each
// path it recorded, so the retry of a first push that died writes a wiped
// tree again.
func TestMirrorRetryOntoAWipedRootWritesEveryFileAgain(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	if rep, err := f.pushCrashing(t, func(c transportCall) bool {
		return c.op == "put" && strings.Contains(c.name, IndexDirName+"/run-")
	}, crashBefore); !crashedOn(rep, err) {
		t.Fatalf("crashing first push = %v, want the injected crash", err)
	}
	if err := os.RemoveAll(f.dst); err != nil {
		t.Fatal(err)
	}

	if rep, err := f.push(t, Options{Init: true}); err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("retry: status=%q err=%v", rep.Status, err)
	}
	if f.readDest(t, "a.txt") != "alpha" {
		t.Fatal("the retry left the file out")
	}
}
