package sync

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

// restoreCountingFetches restores "pics" into target and tallies the
// artifacts read from the destination, by the directory they sit in.
func (f *nativeContentFixture) restoreCountingFetches(t *testing.T, target string) (Report, map[string]int) {
	t.Helper()
	ctx := context.Background()
	dest := f.pair.Destination
	fetch, tr, names, release, err := archiveFetcher(ctx, dest, f.pair.Volume.Name, false)
	if err != nil {
		t.Fatalf("archiveFetcher: %v", err)
	}
	defer release()
	fetched := map[string]int{}
	ar := &archiveRestore{
		store: f.store, tr: tr, names: names, vol: f.pair.Volume, dest: dest, volID: f.volumeID(t),
		placer: newRestorePlacer(f.pair.Volume, 0, false, RestoreOptions{ToPath: target}),
		fetchTo: func(ctx context.Context, name, localPath string, limit int64) error {
			fetched[path.Dir(name)]++
			return fetch(ctx, name, localPath, limit)
		},
	}
	var rep Report
	if err := ar.run(ctx, &rep, ""); err != nil {
		t.Fatalf("restore: %v (rep=%+v)", err, rep)
	}
	return rep, fetched
}

// pushed is a fixture with files indexed and pushed once.
func pushed(t *testing.T, threshold string, files map[string]string) (*nativeContentFixture, Report) {
	t.Helper()
	f := setupNativeContentFixture(t, localContent, threshold)
	for name, content := range files {
		f.write(t, name, content)
	}
	f.index(t)
	return f, f.mustPush(t)
}

// TestObjectRestoreRoundTrip restores a destination holding one object per
// content and confirms every path's bytes come back — resolved from the
// local index and fetched per hash. The run is recorded as kind='restore'.
func TestObjectRestoreRoundTrip(t *testing.T) {
	files := map[string]string{"a.txt": "alpha", "dir/b.txt": "beta", "dir/sub/c.txt": "gamma"}
	f, _ := pushed(t, "1B", files)

	target := t.TempDir()
	rep, err := f.restore(t, RestoreOptions{ToPath: target})
	if err != nil {
		t.Fatalf("restore: %v (rep=%+v)", err, rep)
	}
	if rep.Status != store.RunStatusSuccess {
		t.Fatalf("Status = %q, want success", rep.Status)
	}
	if rep.Transfer.Transferred != int64(len(files)) || rep.Transfer.Errors != 0 {
		t.Fatalf("counts = transferred=%d errors=%d, want %d/0", rep.Transfer.Transferred, rep.Transfer.Errors, len(files))
	}
	for name, content := range files {
		if got := mustReadRestored(t, target, name); got != content {
			t.Fatalf("restored %s = %q, want %q", name, got, content)
		}
	}
	run, err := f.store.GetRun(context.Background(), rep.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Kind != store.RunKindRestore || run.Status != store.RunStatusSuccess {
		t.Fatalf("run = %+v, want a successful restore row", run)
	}
}

// TestPackedRestoreRoundTrip restores a packed destination holding both a
// standalone object (a large file) and several pack members (small files),
// and confirms the pack is fetched exactly once for all its members
// (batch-by-pack) while the object is fetched on its own.
func TestPackedRestoreRoundTrip(t *testing.T) {
	files := map[string]string{
		"big.bin":  strings.Repeat("B", 64), // >= threshold -> object
		"s1.txt":   "one",                   // < threshold -> pack
		"s2.txt":   "two",                   // < threshold -> pack
		"d/s3.txt": "three",                 // < threshold -> pack
	}
	f, _ := pushed(t, "16B", files)

	target := t.TempDir()
	rep, fetched := f.restoreCountingFetches(t, target)
	if rep.Transfer.Transferred != int64(len(files)) {
		t.Fatalf("transferred = %d, want %d", rep.Transfer.Transferred, len(files))
	}
	for name, content := range files {
		if got := mustReadRestored(t, target, name); got != content {
			t.Fatalf("restored %s = %q, want %q", name, got, content)
		}
	}
	if fetched[PacksDirName] != 1 || fetched[ObjectsDirName] != 1 {
		t.Fatalf("fetches = %v, want one pack and one object", fetched)
	}
}

// TestPackedRestoreBringsBackOffloadedFiles: a file whose only copy is on
// the destination comes back, whether it is an object or a pack member, in
// place and with --to, and the next index records it as present again.
func TestPackedRestoreBringsBackOffloadedFiles(t *testing.T) {
	for _, inPlace := range []bool{true, false} {
		for _, shape := range pendingShapes {
			t.Run(fmt.Sprintf("%s in place=%t", shape.name, inPlace), func(t *testing.T) {
				ctx := context.Background()
				f, _ := pushed(t, "8B", map[string]string{"cold.txt": shape.first})
				res, err := offload.Offload(ctx, f.store, f.src, offload.Options{
					Name: "pics", Paths: []string{"."}, Require: []string{"vault"}, RequireDests: declared(f.pair.Destination), Looks: looking(declared(f.pair.Destination), f.src),
				})
				if err != nil || res.Offloaded != 1 {
					t.Fatalf("offload = %+v, %v; want cold.txt offloaded", res, err)
				}

				opts, target := RestoreOptions{}, f.src
				if !inPlace {
					target = t.TempDir()
					opts.ToPath = target
				} else {
					opts.InPlace = true
				}
				rep, err := f.restore(t, opts)
				if err != nil || rep.Status != store.RunStatusSuccess || rep.Transfer.Transferred != 1 {
					t.Fatalf("restore = %+v, %v; want one file transferred", rep, err)
				}
				if got := mustReadRestored(t, target, "cold.txt"); got != shape.first {
					t.Fatalf("restored cold.txt = %q, want %q", got, shape.first)
				}
				if !inPlace {
					return
				}
				f.index(t)
				row, err := f.store.GetByPath(ctx, f.volumeID(t), "cold.txt")
				if err != nil || row.Status != store.StatusPresent {
					t.Fatalf("cold.txt after index = %q, %v; want present", row.Status, err)
				}
			})
		}
	}
}

// TestArchiveRestoreVerifyOnExtract corrupts a landed object at the
// destination and confirms restore re-hashes on the way down: the mismatch
// is refused, the run is not clean, and the corrupt bytes never reach the
// target.
func TestArchiveRestoreVerifyOnExtract(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha"})
	// Tamper with the stored object: same length, different bytes.
	if err := os.WriteFile(f.objectPath("alpha"), []byte("BRAVO"), 0o644); err != nil {
		t.Fatalf("corrupt object: %v", err)
	}

	target := t.TempDir()
	rep, err := f.restore(t, RestoreOptions{ToPath: target})
	if err == nil {
		t.Fatalf("expected a verification failure, got nil (rep=%+v)", rep)
	}
	if rep.Status != store.RunStatusPartial || rep.Transfer.Errors != 1 {
		t.Fatalf("rep = status=%q errors=%d, want partial/1", rep.Status, rep.Transfer.Errors)
	}
	if _, statErr := os.Stat(filepath.Join(target, "a.txt")); statErr == nil {
		t.Fatalf("corrupt bytes were written to the target despite the hash mismatch")
	}
}

// TestPackedRestoreVerifyOnExtractMember corrupts a single member's bytes
// inside a pack — leaving the tar framing and every other member intact — and
// confirms the pack-extraction hash check refuses only that content: its
// target file is never written, while the pack's other members still restore
// correctly. This is the pack-side counterpart of
// TestArchiveRestoreVerifyOnExtract (which covers the standalone-object path),
// exercising the readMember/extractMembers verify-before-write branch and the
// mid-stream continue that lets later members survive a failed one.
func TestPackedRestoreVerifyOnExtractMember(t *testing.T) {
	files := map[string]string{
		"s1.txt": "one",   // < threshold -> pack
		"s2.txt": "two",   // < threshold -> pack (the member we corrupt)
		"s3.txt": "three", // < threshold -> pack
	}
	f, rep := pushed(t, "16B", files)

	// All three tiny files must share one pack, so this genuinely tests
	// "other members in the same pack still restore" rather than trivially
	// separate packs.
	place := map[string]PlacementEntry{}
	for _, p := range f.readPlacementMap(t, rep.RunID) {
		place[p.Blake3] = p
	}
	corrupt := place[blake3Hex("two")]
	if corrupt.Pack == "" {
		t.Fatalf("no placement entry for the corrupted content")
	}
	for _, c := range []string{"one", "three"} {
		if place[blake3Hex(c)].Pack != corrupt.Pack {
			t.Fatalf("expected %q to share the corrupted pack %s; got %+v", c, corrupt.Pack, place[blake3Hex(c)])
		}
	}

	// Flip the "two" member's bytes in the uncompressed tar (same length, so
	// every other member's offset is unchanged), then recompress and write the
	// pack back. The pack key no longer matches the tampered bytes, but restore
	// verifies per member, not per pack — so only s2.txt's re-hash must fail.
	packPath := f.atDestination(PacksDirName, corrupt.Pack)
	packBytes, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatalf("read pack: %v", err)
	}
	tarBytes := decompress(t, packBytes)
	if corrupt.Offset+corrupt.Length > int64(len(tarBytes)) {
		t.Fatalf("placement offset/length exceed the decompressed tar")
	}
	for i := corrupt.Offset; i < corrupt.Offset+corrupt.Length; i++ {
		tarBytes[i] ^= 0xff
	}
	if err := os.WriteFile(packPath, compress(t, tarBytes), 0o644); err != nil {
		t.Fatalf("rewrite tampered pack: %v", err)
	}

	target := t.TempDir()
	rrep, rerr := f.restore(t, RestoreOptions{ToPath: target})
	if rerr == nil {
		t.Fatalf("expected a pack-member verification failure, got nil (rep=%+v)", rrep)
	}
	if rrep.Status != store.RunStatusPartial || rrep.Transfer.Errors != 1 {
		t.Fatalf("rep = status=%q errors=%d, want partial/1", rrep.Status, rrep.Transfer.Errors)
	}
	// The corrupt member's bytes never reach the target...
	if _, statErr := os.Stat(filepath.Join(target, "s2.txt")); statErr == nil {
		t.Fatalf("corrupt pack member was written to the target despite the hash mismatch")
	}
	// ...while the pack's other members restore correctly.
	if rrep.Transfer.Transferred != 2 {
		t.Fatalf("transferred = %d, want 2 (the uncorrupted members)", rrep.Transfer.Transferred)
	}
	for _, name := range []string{"s1.txt", "s3.txt"} {
		if got := mustReadRestored(t, target, name); got != files[name] {
			t.Fatalf("restored %s = %q, want %q", name, got, files[name])
		}
	}
}

// TestArchiveRestoreDedup confirms one fetch serves every path that
// references the same content, and all of them are written.
func TestArchiveRestoreDedup(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "shared", "copy/b.txt": "shared"})

	target := t.TempDir()
	rep, fetched := f.restoreCountingFetches(t, target)
	if rep.Transfer.Transferred != 2 {
		t.Fatalf("transferred = %d, want 2 files written", rep.Transfer.Transferred)
	}
	for _, name := range []string{"a.txt", "copy/b.txt"} {
		if got := mustReadRestored(t, target, name); got != "shared" {
			t.Fatalf("restored %s = %q, want shared", name, got)
		}
	}
	if fetched[ObjectsDirName] != 1 {
		t.Fatalf("fetches = %v, want one for the shared content", fetched)
	}
}

// TestArchiveRestoreInPlacePreservesOverwritten confirms an in-place
// archive restore moves any file it would overwrite under
// .squirrel-restore-history/run-<id>/ before writing the restored bytes —
// the local-side counterpart of sync's --backup-dir. Nothing is destroyed.
func TestArchiveRestoreInPlacePreservesOverwritten(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha"})
	// Diverge the live copy without re-indexing, so the index still maps
	// a.txt onto the "alpha" content.
	live := filepath.Join(f.pair.Volume.Path, "a.txt")
	if err := os.WriteFile(live, []byte("local-edit"), 0o644); err != nil {
		t.Fatalf("edit live copy: %v", err)
	}

	rep, err := f.restore(t, RestoreOptions{InPlace: true})
	if err != nil {
		t.Fatalf("in-place restore: %v (rep=%+v)", err, rep)
	}
	if got, _ := os.ReadFile(live); string(got) != "alpha" {
		t.Fatalf("live a.txt = %q, want the restored alpha", got)
	}
	backup := filepath.Join(f.pair.Volume.Path, RestoreHistoryDirName, "run-"+strconv.FormatInt(rep.RunID, 10), "a.txt")
	if got, err := os.ReadFile(backup); err != nil || string(got) != "local-edit" {
		t.Fatalf("preserved copy = %q err=%v, want the overwritten local-edit", got, err)
	}
}

// TestArchiveRestoreDryRun previews the work without fetching, writing, or
// recording a runs row.
func TestArchiveRestoreDryRun(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha", "b.txt": "beta"})
	// A preview reads nothing, so it works with the destination gone.
	if err := os.RemoveAll(f.dst); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	rep, err := f.restore(t, RestoreOptions{ToPath: target, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run restore: %v", err)
	}
	if rep.Status != store.RunStatusSuccess || rep.RunID != 0 {
		t.Fatalf("rep = status=%q run=%d, want success with no runs row", rep.Status, rep.RunID)
	}
	if rep.Transfer.Transferred != 2 {
		t.Fatalf("preview transferred = %d, want 2", rep.Transfer.Transferred)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("dry-run wrote %d entries into the target", len(entries))
	}
}

// TestArchiveRestoreRefusesSymlinkTarget confirms restore refuses a
// destination path that already exists as a symlink rather than following
// it — following would let a write clobber a path outside the restore
// target. The symlink and its target are both left untouched.
func TestArchiveRestoreRefusesSymlinkTarget(t *testing.T) {
	f, _ := pushed(t, "1B", map[string]string{"a.txt": "alpha"})

	target := t.TempDir()
	outside := filepath.Join(t.TempDir(), "precious.txt")
	if err := os.WriteFile(outside, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(target, "a.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	rep, err := f.restore(t, RestoreOptions{ToPath: target})
	if err == nil {
		t.Fatalf("expected a symlink refusal, got nil (rep=%+v)", rep)
	}
	if rep.Transfer.Errors != 1 || rep.Status != store.RunStatusPartial {
		t.Fatalf("rep = status=%q errors=%d, want partial/1", rep.Status, rep.Transfer.Errors)
	}
	if got, _ := os.ReadFile(outside); string(got) != "precious" {
		t.Fatalf("outside file clobbered through the symlink: %q", got)
	}
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was replaced or removed: mode=%v err=%v", fi.Mode(), err)
	}
}

// TestArchiveRestorePreservesMtime confirms a restored file is stamped with
// the mtime the index recorded, matching the mirror pull, so a follow-up
// index sees no spurious drift.
func TestArchiveRestorePreservesMtime(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	want := time.Unix(1_600_000_000, 0)
	src := filepath.Join(f.pair.Volume.Path, "a.txt")
	if err := os.Chtimes(src, want, want); err != nil {
		t.Fatalf("set source mtime: %v", err)
	}
	f.index(t)
	f.mustPush(t)

	target := t.TempDir()
	if _, err := f.restore(t, RestoreOptions{ToPath: target}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	fi, err := os.Stat(filepath.Join(target, "a.txt"))
	if err != nil {
		t.Fatalf("stat restored: %v", err)
	}
	if fi.ModTime().UnixNano() != want.UnixNano() {
		t.Fatalf("restored mtime = %v, want the index-recorded %v", fi.ModTime(), want)
	}
}

// TestArchiveRestoreLeavesCorrectFiles: a path that already holds its indexed
// bytes keeps its file and modification time and is counted as already
// correct, and a content with no other path is not fetched.
func TestArchiveRestoreLeavesCorrectFiles(t *testing.T) {
	for name, threshold := range map[string]string{"objects": "1B", "object and pack": "10B"} {
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, threshold)
			f.write(t, "a.txt", "alpha")
			f.write(t, "copy/a.txt", "alpha")
			f.write(t, "big.txt", "a larger file")
			f.index(t)
			f.mustPush(t)
			stamp := time.Unix(1_600_000_000, 0)
			if err := os.Chtimes(filepath.Join(f.src, "a.txt"), stamp, stamp); err != nil {
				t.Fatal(err)
			}
			big := blake3.Sum256([]byte("a larger file"))
			if err := os.Remove(filepath.Join(f.dst, ObjectsDirName, namer{}.object(big[:]))); err != nil {
				t.Fatal(err)
			}
			restore := func(dryRun bool, transferred, correct int64) Report {
				t.Helper()
				rep, err := Restore(context.Background(), f.store, f.pair.Volume, f.pair.Destination,
					RestoreOptions{InPlace: true, DryRun: dryRun})
				if err != nil || rep.Transfer.Transferred != transferred || rep.AlreadyCorrect != correct {
					t.Fatalf("dry_run=%t: transferred=%d already_correct=%d err=%v, want %d/%d",
						dryRun, rep.Transfer.Transferred, rep.AlreadyCorrect, err, transferred, correct)
				}
				return rep
			}

			f.write(t, "copy/a.txt", "gamma")
			restore(true, 1, 2)
			if got := mustReadRestored(t, f.src, "copy/a.txt"); got != "gamma" {
				t.Fatalf("dry run wrote copy/a.txt = %q", got)
			}
			rep := restore(false, 1, 2)
			if got := mustReadRestored(t, f.src, "copy/a.txt"); got != "alpha" {
				t.Fatalf("copy/a.txt = %q, want alpha", got)
			}
			history := filepath.Join(f.src, RestoreHistoryDirName, "run-"+strconv.FormatInt(rep.RunID, 10))
			if kept, err := os.ReadDir(history); err != nil || len(kept) != 1 || kept[0].Name() != "copy" {
				t.Fatalf("restore history = %v, %v; want only copy/a.txt", kept, err)
			}
			if fi, err := os.Stat(filepath.Join(f.src, "a.txt")); err != nil || !fi.ModTime().Equal(stamp) {
				t.Fatalf("a.txt was touched: %v, %v", fi, err)
			}

			for _, dir := range []string{ObjectsDirName, PacksDirName} {
				if err := os.RemoveAll(filepath.Join(f.dst, dir)); err != nil {
					t.Fatal(err)
				}
			}
			restore(true, 0, 3)
			restore(false, 0, 3)
		})
	}
}

// TestFailedRestoreRemovesItsTemporaryFiles: an object and a pack member
// that can't be written to their paths leave nothing behind in the
// temporary folder.
func TestFailedRestoreRemovesItsTemporaryFiles(t *testing.T) {
	for name, file := range map[string]string{"object": "a larger file", "pack member": "alpha"} {
		t.Run(name, func(t *testing.T) {
			f, _ := pushed(t, "8B", map[string]string{"a.txt": file})
			target := t.TempDir()
			if err := os.MkdirAll(filepath.Join(target, "a.txt", "in the way"), 0o755); err != nil {
				t.Fatal(err)
			}
			temporary := t.TempDir()
			t.Setenv("TMPDIR", temporary)

			rep, err := f.restore(t, RestoreOptions{ToPath: target})
			if err == nil || rep.Transfer.Errors != 1 {
				t.Fatalf("restore = %v, errors=%d; want a.txt to fail", err, rep.Transfer.Errors)
			}
			left, err := filepath.Glob(filepath.Join(temporary, "squirrel-restore-*"))
			if err != nil || len(left) != 0 {
				t.Errorf("left behind = %v, %v; want no temporary file", left, err)
			}
		})
	}
}
