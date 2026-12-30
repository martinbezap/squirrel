package sync

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
)

// wantNothingPacked asserts that no pack reached its name and that rel's
// content is recorded in none.
func (f *nativeContentFixture) wantNothingPacked(t *testing.T, rel string) {
	t.Helper()
	entries, err := os.ReadDir(f.atDestination(PacksDirName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read %s/: %v", PacksDirName, err)
	}
	if len(entries) != 0 {
		t.Fatalf("%s/ holds %v, want nothing", PacksDirName, entries)
	}
	if _, err := f.store.GetPackMember(context.Background(), f.row(t, rel).ContentID, "vault"); !store.IsNotFound(err) {
		t.Fatalf("GetPackMember %s = %v, want no record", rel, err)
	}
}

// TestPackedDriftedSmallFileIsNeverPacked: a small file whose bytes changed
// since indexing, at the same size and modification time, fails the pack
// being built.
func TestPackedDriftedSmallFileIsNeverPacked(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	src := filepath.Join(f.src, "a.txt")
	indexed, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "a.txt", "ALPHA")
	if err := os.Chtimes(src, indexed.ModTime(), indexed.ModTime()); err != nil {
		t.Fatal(err)
	}

	rep, err := f.push(t, Options{})
	if !errors.Is(err, errContentDrift) || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want a drift refusal", rep.Status, err)
	}
	f.wantNothingPacked(t, "a.txt")
}

// TestPackedPackThatFailedToLandIsNotRecorded: a push whose pack never
// reaches its name fails and records nothing of it, so the next push packs
// the content again.
func TestPackedPackThatFailedToLandIsNotRecorded(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "alpha")
	f.index(t)

	rep, err := f.pushRefusing(t, func(op, name string) bool {
		return op == "rename" && strings.HasPrefix(name, PacksDirName+"/") && !strings.HasPrefix(name, PacksDirName+"/"+packMapPrefix)
	})
	if !errors.Is(err, errRefusedCall) || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want a failed landing", rep.Status, err)
	}
	f.wantNothingPacked(t, "a.txt")

	if retry := f.mustPush(t); retry.Transfer.Transferred != 1 {
		t.Fatalf("retry transferred %d, want the pack", retry.Transfer.Transferred)
	}
}

// TestPackedReadBackRefusesBytesTheDiskChanged: a staged pack that reads
// back as other bytes than were sent is never renamed onto its name.
func TestPackedReadBackRefusesBytesTheDiskChanged(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	f.write(t, "a.txt", "alpha")
	f.index(t)

	rep, err := f.pushVia(t, func(tr transport) transport { return corruptingTransport{tr} })
	if !errors.Is(err, errReadBackMismatch) || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want a read-back mismatch", rep.Status, err)
	}
	f.wantNothingPacked(t, "a.txt")
	f.mustPush(t)
}

// onePackEach makes f pack files of 200 KiB that zstd can't shrink, one to a
// pack, and writes and indexes names.
func onePackEach(t *testing.T, f *nativeContentFixture, names ...string) {
	t.Helper()
	f.pair.Destination.PackSize = 64 << 10
	for _, name := range names {
		var seed int64
		for _, c := range name {
			seed = seed*131 + int64(c)
		}
		f.write(t, name, incompressible(seed))
	}
	f.index(t)
}

func isPack(name string) bool {
	return path.Dir(name) == PacksDirName && !strings.HasPrefix(path.Base(name), packMapPrefix)
}

// packFiles is the packs on the destination.
func (f *nativeContentFixture) packFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.atDestination(PacksDirName))
	if err != nil {
		t.Fatalf("read %s/: %v", PacksDirName, err)
	}
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), packMapPrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func (f *nativeContentFixture) requireEveryMemberMapped(t *testing.T) {
	t.Helper()
	f.requireEveryMemberMappedOn(t, "vault")
}

// requireEveryMemberMappedOn checks that the maps of the successful runs
// together list every member of every pack recorded on destination.
func (f *nativeContentFixture) requireEveryMemberMappedOn(t *testing.T, destination string) {
	t.Helper()
	ctx := context.Background()
	runs, err := f.store.ListRuns(ctx, store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]map[string]bool{}
	for _, run := range runs {
		if run.Kind != store.RunKindSync || run.Status != store.RunStatusSuccess {
			continue
		}
		name := f.atDestination(PacksDirName, fmt.Sprintf("%s%d", packMapPrefix, run.ID))
		if _, err := os.Stat(name); errors.Is(err, os.ErrNotExist) {
			continue
		}
		for _, p := range f.readPlacementMap(t, run.ID) {
			if listed[p.Pack] == nil {
				listed[p.Pack] = map[string]bool{}
			}
			listed[p.Pack][p.Blake3] = true
		}
	}
	records, err := f.store.ListRemotePacks(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		pack, err := f.store.GetPack(ctx, r.PackID)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(listed[hex.EncodeToString(r.PackKey)]); int64(got) != pack.MemberCount {
			t.Fatalf("the maps list %d of the %d members of pack %x", got, pack.MemberCount, r.PackKey)
		}
	}
}

// diesAt is a way for a push to fail with some of its packs landed: what
// makes its transport fail, and how many packs it leaves recorded and on the
// destination.
type diesAt struct {
	name             string
	wrap             func() func(transport) transport
	recorded, landed int
}

func refusingRename(match func(to string) bool) func() func(transport) transport {
	return func() func(transport) transport {
		return func(tr transport) transport {
			return refusingTransport{transport: tr, refuse: func(op, name string) bool { return op == "rename" && match(name) }}
		}
	}
}

// refusingTheThirdPack lets two packs land.
func refusingTheThirdPack() func(transport) transport {
	seen := 0
	return refusingRename(func(to string) bool {
		if !isPack(to) {
			return false
		}
		seen++
		return seen == 3
	})()
}

// dyingBeforeTheSecondRecord is a process that dies with the second pack at
// its name and not yet confirmed there.
func dyingBeforeTheSecondRecord() func(transport) transport {
	renamed := 0
	return func(tr transport) transport {
		return &faultTransport{transport: tr, mode: crashBefore, crashAt: func(c transportCall) bool {
			if c.op == "rename" && isPack(c.to) {
				renamed++
				return false
			}
			return c.op == "flush" && renamed == 2
		}}
	}
}

var deaths = []diesAt{
	{"after two packs", refusingTheThirdPack, 2, 2},
	{"between a landing and its record", dyingBeforeTheSecondRecord, 1, 2},
	{"at the map", refusingRename(func(to string) bool { return strings.HasPrefix(to, PacksDirName+"/"+packMapPrefix) }), 4, 4},
	{"at the segment", refusingRename(func(to string) bool { return path.Base(path.Dir(to)) == ManifestDirName }), 4, 4},
}

// TestPackedRetrySendsOnlyTheMissingPacks: a failed push keeps the packs it
// recorded, verify covers them, and the retry sends the rest, adopts one that
// had landed without its record, and lists them all in its map.
func TestPackedRetrySendsOnlyTheMissingPacks(t *testing.T) {
	names := []string{"a.bin", "b.bin", "c.bin", "d.bin"}
	for _, b := range contentBackends {
		for _, d := range deaths {
			t.Run(b.name+"/"+d.name, func(t *testing.T) {
				f := setupNativeContentFixture(t, b, "1MiB")
				onePackEach(t, f, names...)
				f.oneAtATime()

				rep, err := f.pushVia(t, d.wrap())
				if err == nil || rep.Status != store.RunStatusFailed {
					t.Fatalf("push = status=%q err=%v, want a failure", rep.Status, err)
				}
				if got := len(f.packFiles(t)); got != d.landed {
					t.Fatalf("%d packs landed, want %d", got, d.landed)
				}
				verified, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
				if err != nil || verified.PacksVerified != d.recorded {
					t.Fatalf("verify = %+v, %v; want %d packs verified", verified, err, d.recorded)
				}

				retry := f.mustPush(t)
				if int(retry.Transfer.Transferred) != len(names)-d.recorded {
					t.Fatalf("retry transferred %d, want %d", retry.Transfer.Transferred, len(names)-d.recorded)
				}
				if got := len(f.packFiles(t)); got != len(names) {
					t.Fatalf("%d packs after the retry, want %d and no copy under another name", got, len(names))
				}
				if got := len(f.readPlacementMap(t, retry.RunID)); got != len(names) {
					t.Fatalf("the retry's map lists %d contents, want %d", got, len(names))
				}
				f.requireEveryMemberMapped(t)
			})
		}
	}
}

// TestPackedRecordFailureFailsTheRun: a pack that landed and can't be
// recorded fails the push.
func TestPackedRecordFailureFailsTheRun(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	onePackEach(t, f, "a.bin", "b.bin")
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER no_record BEFORE INSERT ON remote_packs BEGIN SELECT RAISE(ABORT, 'no room'); END`); err != nil {
		t.Fatal(err)
	}

	rep, err := f.push(t, Options{})
	if err == nil || !strings.Contains(err.Error(), "record pack") || rep.Status != store.RunStatusFailed {
		t.Fatalf("push = status=%q err=%v, want the failed record to fail it", rep.Status, err)
	}
	if got := len(f.packFiles(t)); got != 1 {
		t.Fatalf("%d packs landed, want the push to stop at the first", got)
	}
	if _, err := db.Exec(`DROP TRIGGER no_record`); err != nil {
		t.Fatal(err)
	}
	f.mustPush(t)
	f.requireEveryMemberMapped(t)
}

// TestPackedRetryMapsAPackWhoseFileIsGone: a file deleted between the failed
// push and the retry keeps its line in the retry's map.
func TestPackedRetryMapsAPackWhoseFileIsGone(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MiB")
	onePackEach(t, f, "a.bin", "b.bin", "c.bin")
	if _, err := f.pushVia(t, refusingTheThirdPack()); err == nil {
		t.Fatal("push succeeded, want a failure")
	}
	for _, name := range []string{"a.bin", "b.bin"} {
		if err := os.Remove(filepath.Join(f.src, name)); err != nil {
			t.Fatal(err)
		}
	}
	f.index(t)

	retry := f.mustPush(t)
	if got := len(f.readPlacementMap(t, retry.RunID)); got != 3 {
		t.Fatalf("the retry's map lists %d contents, want the two gone and the one sent", got)
	}
	f.requireEveryMemberMapped(t)
}

// TestPackedMapNamesItsOwnDestinationsPack: content another packed
// destination holds in a different pack is listed with the pack recorded on
// the destination the map is written to.
func TestPackedMapNamesItsOwnDestinationsPack(t *testing.T) {
	p := setupPackedDestinations(t, map[string]string{"one": "1MiB", "two": "1MiB"})
	p.writeAndIndex(t, map[string]string{"a.txt": "alpha"})
	first := p.syncTo(t, "two")
	p.writeAndIndex(t, map[string]string{"b.txt": "beta"})
	p.syncTo(t, "one")
	second := p.syncTo(t, "two")

	packs := map[string]string{}
	for _, destination := range []string{"one", "two"} {
		records, err := p.store.ListRemotePacks(context.Background(), destination)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			packs[hex.EncodeToString(r.PackKey)] += destination
		}
	}
	for runID, destination := range map[int64]string{first.RunID: "two", second.RunID: "two"} {
		for _, line := range parseJSONLines[PlacementEntry](t, decryptedWithTestKey(t, filepath.Join(p.roots[destination], PacksDirName, fmt.Sprintf("map-%d", runID)))) {
			if packs[line.Pack] != destination {
				t.Fatalf("map-%d on %q names pack %s recorded on %q", runID, destination, line.Pack, packs[line.Pack])
			}
		}
	}
}

// TestPackedRetryMapsContentTheChangesNeverNamed: a row that no push's changes
// name, as one under a run whose end reads earlier than the push before it
// after the clock stepped back, is planned from the destination's missing
// records. A push of it that fails leaves a pack the retry still lists.
func TestPackedRetryMapsContentTheChangesNeverNamed(t *testing.T) {
	ctx := context.Background()
	f, _ := pushed(t, "1MiB", map[string]string{"a.txt": "alpha"})
	received, err := f.store.BeginRun(ctx, store.RunKindSync, f.volumeID(t), "peer")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, received, store.RunStatusSuccess, "", 0); err != nil {
		t.Fatal(err)
	}
	f.mustPush(t)
	f.write(t, "late.txt", "late")
	if err := f.store.Upsert(ctx, store.FileRow{
		VolumeID: f.volumeID(t), Path: "late.txt", Blake3: mustHex(t, blake3Hex("late")),
		SizeBytes: 4, MtimeNs: f.mtimeNs(t, "late.txt"), Status: store.StatusPresent,
		FirstSeenRunID: received, LastSeenRunID: received, IndexedAtNs: store.NowNs(),
	}, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := f.pushVia(t, refusingRename(func(to string) bool { return path.Base(path.Dir(to)) == ManifestDirName })()); err == nil {
		t.Fatal("push succeeded, want a failure at the segment")
	}
	retry := f.mustPush(t)
	if segment := f.readSegment(t, retry.RunID); len(segment) != 0 {
		t.Fatalf("the retry's segment = %+v, want the file named by no run's changes", segment)
	}
	if got := f.readPlacementMap(t, retry.RunID); len(got) != 1 || got[0].Blake3 != blake3Hex("late") {
		t.Fatalf("the retry's map = %+v, want the content of the failed push", got)
	}
	f.requireEveryMemberMapped(t)
}

// TestPackedMapListsAFailedPushsPackAfterAPushToAMachine: a successful push to
// a machine named like the destination leaves the failed push's pack to be
// mapped.
func TestPackedMapListsAFailedPushsPackAfterAPushToAMachine(t *testing.T) {
	ctx := context.Background()
	f, _ := pushed(t, "1MiB", map[string]string{"a.txt": "alpha"})
	f.write(t, "late.txt", "late")
	f.index(t)
	if _, err := f.pushVia(t, refusingRename(func(to string) bool { return path.Base(path.Dir(to)) == ManifestDirName })()); err == nil {
		t.Fatal("push succeeded, want a failure at the segment")
	}
	machine, err := f.store.GetOrCreateOriginNode(ctx, "vault")
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := f.store.BeginSyncRunIfClear(ctx, store.SyncRunSpec{
		VolumeID: f.volumeID(t), Destination: "vault", PeerNodeID: sql.NullInt64{Int64: machine.ID, Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRun(ctx, id, store.RunStatusSuccess, "", 2); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(f.src, "late.txt")); err != nil {
		t.Fatal(err)
	}
	f.write(t, "next.txt", "next")
	f.index(t)
	f.mustPush(t)
	f.requireEveryMemberMapped(t)
}

// TestPackedRecordedMembersAreMappedAfterAReset: a push of a reset
// destination that dies with packs landed leaves none without a line, with a
// wiped root or a kept one, for two volumes.
func TestPackedRecordedMembersAreMappedAfterAReset(t *testing.T) {
	for _, wiped := range []bool{true, false} {
		t.Run(fmt.Sprintf("wiped=%t", wiped), func(t *testing.T) {
			v := setupTwoVolumes(t, config.FormatEncrypted)
			v.mustPush(t, "pics")
			v.mustPush(t, "docs")
			if wiped {
				v.resetAndWipe(t)
			} else if _, _, err := v.store.ResetDestination(context.Background(), "one"); err != nil {
				t.Fatal(err)
			}
			for _, volume := range []string{"pics", "docs"} {
				if _, err := v.push(t, volume, dyingAtSecondArtifact); err == nil {
					t.Fatalf("dying push of %s succeeded", volume)
				}
				if err := os.Remove(filepath.Join(v.vols[volume].Path, "a.bin")); err != nil {
					t.Fatal(err)
				}
				if _, err := index.Index(context.Background(), v.store, v.vols[volume].Path, index.Options{Name: volume}); err != nil {
					t.Fatal(err)
				}
				v.mustPush(t, volume)
			}
			dest := &nativeContentFixture{store: v.store, dst: v.dest.Root}
			dest.requireEveryMemberMappedOn(t, "one")
		})
	}
}
