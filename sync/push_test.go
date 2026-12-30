package sync

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// entriesAtDestination lists every file and directory under the destination
// root.
func (f *nativeContentFixture) entriesAtDestination(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(f.dst, func(p string, _ fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && p != f.dst {
			out = append(out, strings.TrimPrefix(p, f.dst+string(filepath.Separator)))
		}
		return err
	})
	if err != nil {
		t.Fatalf("walk destination: %v", err)
	}
	return out
}

// TestPushRefusesWipedRootWithUploadRecords: a root wiped without a
// `squirrel destination reset` and re-marked looks like a fresh start, but
// the upload records still claim its content. Starting over would skip
// every recorded object, write a segment mapping paths onto bytes that are
// gone, and close the run as success, so the push refuses instead. A reset
// clears the records and lifts the refusal.
func TestPushRefusesWipedRootWithUploadRecords(t *testing.T) {
	for _, threshold := range []string{"1B", "1MiB"} {
		t.Run(threshold, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, threshold)
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			rootMarker := readArtifact(t, f.rootMarkerFile())

			if err := os.RemoveAll(f.dst); err != nil {
				t.Fatal(err)
			}
			writeFile(t, f.rootMarkerFile(), string(rootMarker))
			f.putMarker(t, "pics", volmark.Marker{Volume: "pics"})
			markersOnly := f.entriesAtDestination(t)

			rep, err := f.push(t, Options{})
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "destination reset") {
				t.Fatalf("push to a wiped root: err = %v, want a refusal naming `destination reset`", err)
			}
			if rep.Status != store.RunStatusRefused {
				t.Fatalf("Status = %q, want refused", rep.Status)
			}
			if after := f.entriesAtDestination(t); !slices.Equal(after, markersOnly) {
				t.Fatalf("the refused push wrote to the root: %v, want only the markers %v", after, markersOnly)
			}

			if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
				t.Fatalf("ResetDestination: %v", err)
			}
			if rep := f.mustPush(t); rep.Transfer.Transferred == 0 && threshold == "1B" {
				t.Fatalf("push after reset transferred nothing: %+v", rep.Transfer)
			}
		})
	}
}

// twoVolumes is the volumes "pics" and "docs" on one destination, "one", of
// the given layout. Each volume holds two files too large to share a pack.
type twoVolumes struct {
	store *store.Store
	dest  *config.Destination
	vols  map[string]*config.Volume
	files map[string]map[string]string
}

func setupTwoVolumes(t *testing.T, layout string) twoVolumes {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "one")
	body := fmt.Sprintf("[destinations.one]\ntype = \"local\"\nroot = %q\nformat = %q\n", root, layout)
	if layout == config.FormatEncrypted {
		body += "pack_size = \"64KiB\"\n"
	}
	names := []string{"pics", "docs"}
	for _, name := range names {
		src := filepath.Join(dir, "src-"+name)
		if err := os.Mkdir(src, 0o755); err != nil {
			t.Fatal(err)
		}
		body += fmt.Sprintf("\n[volumes.%s]\npath = %q\nsync_to = [\"one\"]\n", name, src)
	}
	cfg := loadTestConfig(t, filepath.Join(dir, "config.toml"), body)
	s, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if layout == config.FormatEncrypted {
		packsBelow(t, cfg.Destinations["one"], "1MiB")
	}
	v := twoVolumes{store: s, dest: cfg.Destinations["one"], vols: cfg.Volumes, files: map[string]map[string]string{}}
	for i, name := range names {
		v.files[name] = map[string]string{"a.bin": incompressible(int64(2*i + 1)), "b.bin": incompressible(int64(2*i + 2))}
		for rel, content := range v.files[name] {
			if err := os.WriteFile(filepath.Join(v.vols[name].Path, rel), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := index.Index(context.Background(), s, v.vols[name].Path, index.Options{Name: name}); err != nil {
			t.Fatalf("index %s: %v", name, err)
		}
	}
	return v
}

// incompressible is 200 KiB zstd can't shrink, the same for the same seed.
func incompressible(seed int64) string {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], uint64(seed))
	out := make([]byte, 200<<10)
	_, _ = rand.NewChaCha8(key).Read(out)
	return string(out)
}

// push runs one --init push of volume through wrap's transport, nil for
// none.
func (v twoVolumes) push(t *testing.T, volume string, wrap func(transport) transport) (Report, error) {
	t.Helper()
	h, err := HandlerFor(v.store, nil, Pair{Volume: v.vols[volume], Destination: v.dest})
	if err != nil {
		t.Fatalf("HandlerFor: %v", err)
	}
	var root *destinationRoot
	switch h := h.(type) {
	case *packedHandler:
		root = h.art.destinationRoot
	case *mirrorHandler:
		root = h.destinationRoot
	}
	if wrap != nil {
		root.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
			raw, err := openDestinationTransport(ctx, d)
			if err != nil {
				return nil, err
			}
			return wrap(raw), nil
		}
	}
	return h.Push(context.Background(), Options{Init: true})
}

func (v twoVolumes) mustPush(t *testing.T, volume string) Report {
	t.Helper()
	rep, err := v.push(t, volume, nil)
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("sync %s: status=%q err=%v warnings=%v", volume, rep.Status, err, rep.Warnings)
	}
	return rep
}

func (v twoVolumes) resetAndWipe(t *testing.T) {
	t.Helper()
	if _, _, err := v.store.ResetDestination(context.Background(), "one"); err != nil {
		t.Fatalf("ResetDestination: %v", err)
	}
	if err := os.RemoveAll(v.dest.Root); err != nil {
		t.Fatal(err)
	}
}

func (v twoVolumes) requireRestore(t *testing.T, volume string) {
	t.Helper()
	target := t.TempDir()
	rep, err := Restore(context.Background(), v.store, v.vols[volume], v.dest, RestoreOptions{ToPath: target})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("restore %s: status=%q err=%v failed=%+v", volume, rep.Status, err, rep.Transfer.FailedFiles)
	}
	for rel, content := range v.files[volume] {
		if mustReadRestored(t, target, rel) != content {
			t.Fatalf("restore %s: %s differs", volume, rel)
		}
	}
}

// dyingAtSecondArtifact is a transport whose process dies with one file or
// pack landed.
func dyingAtSecondArtifact(tr transport) transport {
	landed := 0
	return &faultTransport{transport: tr, mode: crashBefore, crashAt: func(c transportCall) bool {
		if c.op != "rename" || path.Base(c.to) == volmark.MarkerName || c.to == rootMarkerName {
			return false
		}
		landed++
		return landed == 2
	}}
}

// TestPushAfterAResetOntoAWipedRoot: every volume of a reset destination
// whose root was wiped syncs again, in either order and also when its first
// push dies midway, naming every file in its segment and restoring it.
func TestPushAfterAResetOntoAWipedRoot(t *testing.T) {
	for _, layout := range []string{config.FormatMirror, config.FormatEncrypted} {
		for _, order := range [][]string{{"pics", "docs"}, {"docs", "pics"}} {
			for _, dies := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s first/dies=%t", layout, order[0], dies), func(t *testing.T) {
					v := setupTwoVolumes(t, layout)
					v.mustPush(t, "pics")
					v.mustPush(t, "docs")
					v.resetAndWipe(t)
					for _, volume := range order {
						if dies {
							if rep, err := v.push(t, volume, dyingAtSecondArtifact); err == nil || rep.Status != store.RunStatusFailed {
								t.Fatalf("dying push of %s: status=%q err=%v, want a failure", volume, rep.Status, err)
							}
						}
						rep := v.mustPush(t, volume)
						v.requireSegmentNames(t, volume, rep.RunID, len(v.files[volume]))
					}
					for _, volume := range order {
						v.requireRestore(t, volume)
					}
				})
			}
		}
	}
}

func (v twoVolumes) requireSegmentNames(t *testing.T, volume string, runID int64, files int) {
	t.Helper()
	var got []ManifestEntry
	if name := fmt.Sprintf("run-%d", runID); v.dest.Format == config.FormatEncrypted {
		got = parseJSONLines[ManifestEntry](t, decryptedWithTestKey(t, filepath.Join(v.dest.Root, testNames().volumeDir(volume), ManifestDirName, name)))
	} else {
		got = readJSONLines[ManifestEntry](t, filepath.Join(v.dest.Root, volume, IndexDirName, name))
	}
	if len(got) != files {
		t.Fatalf("segment of run %d names %d files, want all %d", runID, len(got), files)
	}
}

// TestPushRefusesARootWipedSinceTheLastReset: a reset explains the missing
// landing evidence of the runs before it alone.
func TestPushRefusesARootWipedSinceTheLastReset(t *testing.T) {
	for _, layout := range []string{config.FormatMirror, config.FormatEncrypted} {
		t.Run(layout, func(t *testing.T) {
			v := setupTwoVolumes(t, layout)
			v.mustPush(t, "pics")
			v.resetAndWipe(t)
			v.mustPush(t, "pics")
			if err := os.RemoveAll(v.dest.Root); err != nil {
				t.Fatal(err)
			}
			if rep, err := v.push(t, "pics", nil); !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
				t.Fatalf("push to a root wiped after the reset: status=%q err=%v, want a refusal", rep.Status, err)
			}
		})
	}
}

// holdTheSameContent gives "docs" the files of "pics", so an upload of
// either records the content of both.
func (v twoVolumes) holdTheSameContent(t *testing.T) {
	t.Helper()
	v.files["docs"] = v.files["pics"]
	for rel, content := range v.files["pics"] {
		if err := os.WriteFile(filepath.Join(v.vols["docs"].Path, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := index.Index(context.Background(), v.store, v.vols["docs"].Path, index.Options{Name: "docs"}); err != nil {
		t.Fatal(err)
	}
}

// strandedHistory leaves upload records on "one" and returns the volume
// that pushes next.
type strandedHistory struct {
	name string
	run  func(t *testing.T, v twoVolumes) (next string)
}

var strandedHistories = []strandedHistory{
	{"first push died", func(t *testing.T, v twoVolumes) string {
		v.dieAtSeal(t, "pics")
		return "pics"
	}},
	{"first push after a reset died", func(t *testing.T, v twoVolumes) string {
		v.mustPush(t, "pics")
		v.resetAndWipe(t)
		v.dieAtSeal(t, "pics")
		return "pics"
	}},
	{"second volume after another synced", func(t *testing.T, v twoVolumes) string {
		v.mustPush(t, "pics")
		return "docs"
	}},
}

// rootLoss takes away the root's uploads.
type rootLoss struct {
	name string
	lose func(t *testing.T, v twoVolumes)
}

var rootLosses = []rootLoss{
	{"wiped", func(t *testing.T, v twoVolumes) {
		if err := os.RemoveAll(v.dest.Root); err != nil {
			t.Fatal(err)
		}
	}},
	{"moved to a folder with other files", func(t *testing.T, v twoVolumes) {
		from := v.dest.Root
		v.dest.Root = t.TempDir()
		copyStored(t, from, v.dest.Root, rootMarkerName)
		writeFile(t, filepath.Join(v.dest.Root, "holiday.txt"), "mine")
	}},
	{"moved to another destination's root with the same volume markers", func(t *testing.T, v twoVolumes) {
		from := v.dest.Root
		v.dest.Root = t.TempDir()
		copyStored(t, from, v.dest.Root, rootMarkerName)
		for volume := range v.vols {
			marker, err := volmark.Marshal(volmark.Marker{Volume: volume})
			if err != nil {
				t.Fatal(err)
			}
			k, err := keys.Parse([]byte(testKeyText))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(v.dest.Root, testNames().volumeDir(volume), volmark.MarkerName), string(sealBytes(t, k, marker)))
		}
		writeFile(t, filepath.Join(v.dest.Root, PacksDirName, strings.Repeat("ab", 32)), ageMagic+" another destination's pack")
	}},
	{"only the volume markers left", func(t *testing.T, v twoVolumes) {
		err := filepath.WalkDir(v.dest.Root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Name() == volmark.MarkerName || d.Name() == rootMarkerName {
				return err
			}
			return os.Remove(p)
		})
		if err != nil {
			t.Fatal(err)
		}
	}},
}

// copyStored copies the file at name under from to the same name under to.
func copyStored(t *testing.T, from, to, name string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(from, name))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(to, name), string(content))
}

// filesButRootMarker lists the files under root except the root marker, which
// a refused push with --init writes onto a root that holds nothing.
func filesButRootMarker(t *testing.T, root string) []string {
	t.Helper()
	return slices.DeleteFunc(filesUnder(t, root), func(name string) bool { return filepath.Base(name) == rootMarkerName })
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// dieAtSeal runs one push of volume that uploads and records everything
// and dies writing its landing evidence.
func (v twoVolumes) dieAtSeal(t *testing.T, volume string) {
	t.Helper()
	rep, err := v.push(t, volume, func(tr transport) transport {
		return refusingTransport{transport: tr, refuse: func(op, name string) bool {
			return op == "rename" && strings.HasPrefix(name, PacksDirName+"/"+packMapPrefix)
		}}
	})
	if !errors.Is(err, errRefusedCall) || rep.Status != store.RunStatusFailed {
		t.Fatalf("dying push of %s: status=%q err=%v, want it to fail at the seal", volume, rep.Status, err)
	}
}

// filesUnder lists every file under root but the volume markers.
func filesUnder(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && !d.IsDir() && d.Name() != volmark.MarkerName {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// requireRefused checks that a push of volume refuses a root that lacks
// lacking of its recorded files, names both ways out and uploads nothing.
func (v twoVolumes) requireRefused(t *testing.T, volume string, lacking int) {
	t.Helper()
	before := filesButRootMarker(t, v.dest.Root)
	rep, err := v.push(t, volume, nil)
	if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused {
		t.Fatalf("push = status=%q err=%v, want a refusal", rep.Status, err)
	}
	for _, part := range []string{fmt.Sprintf("lacks %d file(s)", lacking), "the first in ", "the right root or the missing files back", "squirrel verify one", "squirrel destination reset one", "--init"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("refusal = %q, want it to hold %q", err, part)
		}
	}
	if after := filesButRootMarker(t, v.dest.Root); !slices.Equal(after, before) {
		t.Fatalf("the refused push left %v, was %v", after, before)
	}
}

func (v twoVolumes) dryRun(t *testing.T, volume string) (Report, error) {
	t.Helper()
	return RunPair(context.Background(), v.store, nil, Pair{Volume: v.vols[volume], Destination: v.dest}, Options{DryRun: true})
}

// requireFreeable asserts how many of the volume's files `squirrel offload`
// would delete on the word of "one".
func (v twoVolumes) requireFreeable(t *testing.T, volume string, want int) {
	t.Helper()
	rep, err := offload.Offload(context.Background(), v.store, v.vols[volume].Path, offload.Options{KeyRefusal: everyKeyChecked,
		Name: volume, Paths: []string{"."}, Require: []string{"one"}, RequireDests: declared(v.dest), Looks: takenAsRecorded(declared(v.dest)), DryRun: true,
	})
	if err != nil || rep.Offloaded != want {
		t.Fatalf("offload %s would free %d file(s), err=%v; want %d: %+v", volume, rep.Offloaded, err, want, rep.Results)
	}
}

// requireMethod asserts what the volume's durability vector for "one" says
// to a peer.
func (v twoVolumes) requireMethod(t *testing.T, volume, want string) {
	t.Helper()
	row, err := v.store.GetVolumeByName(context.Background(), volume)
	if err != nil {
		t.Fatal(err)
	}
	components, err := v.store.ListDestinationRunIDs(context.Background(), row.ID, "one")
	if err != nil || len(components) != 1 || components[0].VerifyMethod != want {
		t.Fatalf("vector of %s = %+v, err=%v; want one component at %q", volume, components, err, want)
	}
}

// lostRoot damages the root of a destination both volumes are on. restore
// puts it back as it was, and held files of each volume are lacking until
// then.
type lostRoot struct {
	name string
	held int
	lose func(t *testing.T, v twoVolumes) (restore func())
}

var lostRoots = []lostRoot{
	{"one file deleted", 1, func(t *testing.T, v twoVolumes) func() {
		return setAside(t, v, func() {
			for _, dir := range []string{ObjectsDirName, PacksDirName} {
				found, err := filepath.Glob(filepath.Join(v.dest.Root, dir, strings.Repeat("?", 64)))
				if err != nil {
					t.Fatal(err)
				}
				if len(found) > 0 {
					if err := os.Remove(found[0]); err != nil {
						t.Fatal(err)
					}
					return
				}
			}
			t.Fatal("no object or pack to delete")
		})
	}},
	{"only the volume markers left", 2, func(t *testing.T, v twoVolumes) func() {
		return setAside(t, v, func() { rootLosses[len(rootLosses)-1].lose(t, v) })
	}},
	{"an older copy put back", 1, func(t *testing.T, v twoVolumes) func() {
		older := t.TempDir()
		if err := os.CopyFS(older, os.DirFS(v.dest.Root)); err != nil {
			t.Fatal(err)
		}
		content := incompressible(9)
		v.files["pics"]["c.bin"] = content
		for _, volume := range []string{"pics", "docs"} {
			writeFile(t, filepath.Join(v.vols[volume].Path, "c.bin"), content)
			if _, err := index.Index(context.Background(), v.store, v.vols[volume].Path, index.Options{Name: volume}); err != nil {
				t.Fatal(err)
			}
			v.mustPush(t, volume)
		}
		newer := v.dest.Root
		v.dest.Root = older
		return func() { v.dest.Root = newer }
	}},
}

// setAside keeps a copy of the root, damages the root, and returns what puts
// the copy in its place.
func setAside(t *testing.T, v twoVolumes, damage func()) (restore func()) {
	t.Helper()
	kept := t.TempDir()
	if err := os.CopyFS(kept, os.DirFS(v.dest.Root)); err != nil {
		t.Fatal(err)
	}
	damage()
	return func() {
		if err := os.RemoveAll(v.dest.Root); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(v.dest.Root, os.DirFS(kept)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRefusedPushWithdrawsTheProofOfWhatTheRootLacks(t *testing.T) {
	for layout, packThreshold := range map[string]int64{"packs": 1 << 20, "large objects": 1} {
		for _, loss := range lostRoots {
			t.Run(layout+"/"+loss.name, func(t *testing.T) {
				t.Parallel()
				v := setupTwoVolumes(t, config.FormatEncrypted)
				v.dest.PackThreshold = packThreshold
				v.holdTheSameContent(t)
				v.mustPush(t, "pics")
				v.mustPush(t, "docs")
				restore := loss.lose(t, v)
				files := len(v.files["pics"])

				if _, err := v.dryRun(t, "pics"); !errors.Is(err, ErrRefused) {
					t.Fatalf("dry run = %v, want a refusal", err)
				}
				v.requireFreeable(t, "pics", files)
				v.requireRefused(t, "pics", loss.held)
				v.requireFreeable(t, "pics", files-loss.held)
				v.requireFreeable(t, "docs", files-loss.held)
				v.requireMethod(t, "pics", store.VerifyMethodPresenceSize)
				v.requireMethod(t, "docs", store.VerifyMethodPresenceSize)

				restore()
				if _, err := VerifyRemote(context.Background(), v.store, v.dest); err != nil {
					t.Fatalf("VerifyRemote: %v", err)
				}
				v.requireFreeable(t, "pics", files)
				v.requireFreeable(t, "docs", files)
				v.requireMethod(t, "pics", store.VerifyMethodFingerprint)
				v.requireMethod(t, "docs", store.VerifyMethodFingerprint)
			})
		}
	}
}

// brokenList is a destination where a file vanishes while dir is listed.
type brokenList struct {
	transport
	dir string
}

func (b brokenList) List(ctx context.Context, dir string) ([]entry, error) {
	if dir == b.dir {
		return nil, &fs.PathError{Op: "lstat", Path: dir + "/gone", Err: fs.ErrNotExist}
	}
	return b.transport.List(ctx, dir)
}

func TestPushKeepsTheProofWhenAListingFails(t *testing.T) {
	v := setupTwoVolumes(t, config.FormatEncrypted)
	v.mustPush(t, "pics")
	_, err := v.push(t, "pics", func(tr transport) transport { return brokenList{tr, PacksDirName} })
	if err == nil || errors.Is(err, ErrRefused) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("push = %v, want the listing's error and no refusal", err)
	}
	v.requireFreeable(t, "pics", len(v.files["pics"]))
}

func TestRefusedPushReportsAFailedWithdrawal(t *testing.T) {
	for layout, table := range map[string]string{config.FormatEncrypted: "remote_packs", config.FormatMirror: "remote_paths"} {
		t.Run(layout, func(t *testing.T) {
			v := setupTwoVolumes(t, layout)
			v.mustPush(t, "pics")
			db, err := sql.Open("sqlite", v.store.Path())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			if _, err := db.Exec(`CREATE TRIGGER no_withdrawal BEFORE UPDATE OF verified_at_ns ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'no room'); END`); err != nil {
				t.Fatal(err)
			}
			rootLosses[len(rootLosses)-1].lose(t, v)
			rep, err := v.push(t, "pics", nil)
			if !errors.Is(err, ErrRefused) || rep.Status != store.RunStatusRefused || !strings.Contains(err.Error(), "no room") {
				t.Fatalf("push = status=%q err=%v, want a refusal that names the failed withdrawal", rep.Status, err)
			}
			if strings.Contains(err.Error(), proofIsGone) {
				t.Fatalf("refusal = %q, want no claim that the proof is gone", err)
			}
		})
	}
}

// resetAndPushBoth takes the refusal's second way out.
func (v twoVolumes) resetAndPushBoth(t *testing.T) {
	t.Helper()
	if _, _, err := v.store.ResetDestination(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	for _, volume := range []string{"pics", "docs"} {
		v.mustPush(t, volume)
		v.requireRestore(t, volume)
	}
}

// TestPackedPushRefusesARootThatLacksItsUploads: a push that would leave
// content out on a record whose object or pack is not at the root refuses
// and uploads nothing, and each way out the refusal names ends with every
// file on the destination.
func TestPackedPushRefusesARootThatLacksItsUploads(t *testing.T) {
	for name, packThreshold := range map[string]int64{"packs": 1 << 20, "large objects": 1} {
		for _, h := range strandedHistories {
			for _, loss := range rootLosses {
				t.Run(name+"/"+h.name+"/"+loss.name, func(t *testing.T) {
					t.Parallel()
					v := setupTwoVolumes(t, config.FormatEncrypted)
					v.dest.PackThreshold = packThreshold
					v.holdTheSameContent(t)
					next := h.run(t, v)
					original := v.dest.Root
					loss.lose(t, v)
					v.requireRefused(t, next, 2)
					if lost := v.dest.Root; lost != original {
						v.dest.Root = original
						v.mustPush(t, next)
						v.requireRestore(t, next)
						v.dest.Root = lost
					}
					v.resetAndPushBoth(t)
				})
			}
		}
	}
}

// TestPackedPushLooksOnlyAtWhatItLeavesOut: a lost or cut pack refuses the
// pushes of the volume that relies on it, a later one included, and no
// other volume's.
func TestPackedPushLooksOnlyAtWhatItLeavesOut(t *testing.T) {
	for name, damage := range map[string]func(pack string) error{
		"lost": os.Remove,
		"cut":  func(pack string) error { return os.Truncate(pack, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := setupTwoVolumes(t, config.FormatEncrypted)
			v.mustPush(t, "pics")
			packs, err := filepath.Glob(filepath.Join(v.dest.Root, PacksDirName, strings.Repeat("?", 64)))
			if err != nil || len(packs) != 2 {
				t.Fatalf("packs of pics = %v, %v; want 2", packs, err)
			}
			if err := damage(packs[0]); err != nil {
				t.Fatal(err)
			}
			v.mustPush(t, "docs")
			v.requireRestore(t, "docs")
			v.requireFreeable(t, "pics", 1)
			v.requireRefused(t, "pics", 1)
		})
	}
}

// TestPushDryRunBeforeTheRootExists: a dry run of a packed destination
// whose root is not there passes before the first upload, and refuses once
// squirrel records one.
func TestPushDryRunBeforeTheRootExists(t *testing.T) {
	v := setupTwoVolumes(t, config.FormatEncrypted)
	dryRun := func() (Report, error) { return v.dryRun(t, "pics") }
	if rep, err := dryRun(); err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("dry run = status=%q err=%v, want success", rep.Status, err)
	}
	v.dieAtSeal(t, "pics")
	if err := os.RemoveAll(v.dest.Root); err != nil {
		t.Fatal(err)
	}
	if _, err := dryRun(); !errors.Is(err, ErrRefused) {
		t.Fatalf("dry run over the lost root = %v, want a refusal", err)
	}
}
