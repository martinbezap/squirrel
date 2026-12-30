package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

func (f *mirrorFixture) verify(t *testing.T) RemoteVerifyReport {
	t.Helper()
	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err != nil {
		t.Fatalf("VerifyRemote: %v", err)
	}
	return rep
}

// TestVerifyMirrorChecksEveryStoredCopy: a pass checks the live and the
// displaced copies, re-reads a slice of them on a local
// disk, and stays clean while they hold what squirrel stored.
func TestVerifyMirrorChecksEveryStoredCopy(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "v1")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.write(t, "a.txt", "v2")
	f.index(t)
	f.mustPush(t)

	rep := f.verify(t)
	if !rep.Clean() || rep.Paths != 3 || rep.PathsReread == 0 || rep.RunID == 0 {
		t.Fatalf("rep = %+v, want a clean pass over 3 copies that re-read some", rep)
	}
	run, err := f.store.GetRun(context.Background(), rep.RunID)
	if err != nil || run.Status != store.RunStatusSuccess || run.FileCount != 3 {
		t.Fatalf("run = %+v, %v; want a successful audit over 3 copies", run, err)
	}
}

// TestVerifyMirrorRereadRotates: successive passes re-read the least
// recently verified copies first, so every copy is re-read in turn.
func TestVerifyMirrorRereadRotates(t *testing.T) {
	f := setupMirrorFixture(t)
	for _, name := range []string{"a", "b", "c", "d"} {
		f.write(t, name, "same size")
	}
	f.index(t)
	f.mustPush(t)
	reread := map[int64]bool{}
	for range 4 {
		next, err := f.store.ListStoredRemotePaths(context.Background(), "usb")
		if err != nil {
			t.Fatal(err)
		}
		if rep := f.verify(t); rep.PathsReread != 1 {
			t.Fatalf("pass re-read %d copies, want the one a tenth of the bytes needs", rep.PathsReread)
		}
		reread[next[0].ID] = true
	}
	if len(reread) != 4 {
		t.Fatalf("four passes re-read %d distinct copies, want all four in turn", len(reread))
	}
}

// TestVerifyMirrorFindingsMarkCopiesLost: a copy deleted, changed in size
// and mtime, or changed behind an unchanged size and mtime is a finding:
// its row becomes lost, the destination's alarm latches, and the next push
// writes each path again although the index did not change.
func TestVerifyMirrorFindingsMarkCopiesLost(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "gone.txt", "gone")
	f.write(t, "grown.txt", "grown")
	f.write(t, "flipped.txt", "flipped")
	f.index(t)
	f.mustPush(t)

	if err := os.Remove(f.dest("gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.dest("grown.txt"), []byte("grown, and longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	flipped := f.dest("flipped.txt")
	fi, _ := os.Stat(flipped)
	if err := os.WriteFile(flipped, []byte("FLIPPED"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(flipped, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	found := f.verify(t)
	if found.Clean() || len(found.PathsMissing) != 1 || len(found.PathsChanged) != 2 || !found.AlarmRaised {
		t.Fatalf("rep = %+v, want one copy missing, two changed, and the alarm raised", found)
	}
	if got := f.lostPaths(t); len(got) != 3 {
		t.Fatalf("lost = %v, want all three copies", got)
	}
	if comps := volumeComponents(t, f.store, "usb"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodPresenceSize {
		t.Fatalf("vector after the findings = %+v, want it demoted to presence+size", comps)
	}

	rep := f.mustPush(t)
	if rep.Transfer.Transferred != 3 {
		t.Fatalf("repair push transferred %d, want the three lost paths", rep.Transfer.Transferred)
	}
	if f.readDest(t, "gone.txt") != "gone" || f.readDest(t, "grown.txt") != "grown" || f.readDest(t, "flipped.txt") != "flipped" {
		t.Fatal("the repair push did not restore the lost copies")
	}
	f.checkInvariants(t, nil)
	if comps := volumeComponents(t, f.store, "usb"); comps[0].VerifyMethod != store.VerifyMethodFingerprint {
		t.Fatalf("vector after the repair = %+v, want fingerprint-verified again", comps)
	}
	if rep := f.verify(t); !rep.Clean() {
		t.Fatalf("pass after the repair = %+v, want clean", rep)
	}
}

// TestVerifyMirrorGoesOnPastACopyItCannotRead: a copy that can't be looked
// at or re-read stops counting without an alarm of its own, the others are
// still checked, and a pass that reads it brings it back.
func TestVerifyMirrorGoesOnPastACopyItCannotRead(t *testing.T) {
	f := setupMirrorFixture(t)
	for _, file := range [][2]string{{"a.txt", "x"}, {"b.txt", "a much longer file"}, {"d/c.txt", "in a folder"}} {
		f.write(t, file[0], file[1])
		f.index(t)
		f.mustPush(t)
	}
	unreadable(t, f.dest("a.txt"))
	folder := f.dest("d")
	if err := os.Chmod(folder, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
	flipped := f.dest("b.txt")
	fi, _ := os.Stat(flipped)
	if err := os.WriteFile(flipped, []byte("A MUCH LONGER FILE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(flipped, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}

	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err == nil || len(rep.PathsChanged) != 1 || !rep.AlarmRaised {
		t.Fatalf("VerifyRemote = %+v, %v; want the changed copy found and the pass failed", rep, err)
	}
	if got := f.lostPaths(t); !slices.Equal(got, []string{"b.txt"}) {
		t.Fatalf("lost = %v, want b.txt alone", got)
	}
	f.requireVerified(t, "a.txt", false)
	f.requireVerified(t, "d/c.txt", false)
	if advice := f.adviceFor(t, "a.txt"); !strings.Contains(advice, `"When nothing verified proves a file"`) {
		t.Errorf("advice = %q, want the guide's section named", advice)
	}

	if err := os.Chmod(f.dest("a.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.verify(t)
	}
	f.requireVerified(t, "a.txt", true)
	f.requireVerified(t, "d/c.txt", true)
}

// adviceFor is the offload gate's advice for rel.
func (f *mirrorFixture) adviceFor(t *testing.T, rel string) string {
	t.Helper()
	res, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{rel}, Require: []string{"usb"}, RequireDests: declared(f.pair.Destination), Looks: looking(declared(f.pair.Destination), f.src), DryRun: true,
	})
	if err != nil || len(res.Results) != 1 || len(res.Results[0].Failures) != 1 {
		t.Fatalf("offload = %+v, %v; want %s refused once", res, err, rel)
	}
	return res.Results[0].Failures[0].Advice
}

// requireVerified checks whether a verified copy on the mirror backs the
// content of rel.
func (f *mirrorFixture) requireVerified(t *testing.T, rel string, want bool) {
	t.Helper()
	ctx := context.Background()
	row, err := f.store.GetByPath(ctx, f.volumeID(t), rel)
	if err != nil {
		t.Fatal(err)
	}
	proofs, err := f.store.ContentProofKeys(ctx, row.ContentID, "usb")
	if got := len(proofs) > 0; err != nil || got != want {
		t.Errorf("%s verified = %t, %v; want %t", rel, got, err, want)
	}
}

func (f *mirrorFixture) lostPaths(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, r := range f.rows(t) {
		if r.State == store.RemotePathLost {
			out = append(out, r.Path)
		}
	}
	return out
}

// TestVerifyMirrorOverSFTPReadsCopiesBack: on a server that runs no
// commands, a pass reads the copies back as on a disk, finds one that went
// missing and one damaged behind an unchanged size and mtime.
func TestVerifyMirrorOverSFTPReadsCopiesBack(t *testing.T) {
	f := setupMirrorFixtureOn(t, sftpBackend)
	f.write(t, "a.txt", "alpha")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.requireVerified(t, "a.txt", false)
	if rep := f.verify(t); !rep.Clean() || rep.Paths != 2 || rep.PathsReread != 2 || rep.PathsHashed != 0 {
		t.Fatalf("rep = %+v, want both copies read back", rep)
	}
	f.requireVerified(t, "a.txt", true)
	if err := os.Remove(filepath.Join(f.dst, "pics", "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.damageQuietly(t, "b.txt")
	rep := f.verify(t)
	if !slices.Equal(rep.PathsMissing, []string{"pics/a.txt"}) || !slices.Equal(rep.PathsChanged, []string{"pics/b.txt"}) {
		t.Fatalf("missing = %v, changed = %v; want a.txt missing and b.txt changed", rep.PathsMissing, rep.PathsChanged)
	}
}

// TestVerifyMirrorRefusesAnUnmountedRoot: a root emptied from under the
// mirror — a disk that is not mounted — fails the pass on the missing
// marker, and marks no copy lost.
func TestVerifyMirrorRefusesAnUnmountedRoot(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	if err := os.RemoveAll(filepath.Join(f.dst, "pics")); err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err == nil || !strings.Contains(err.Error(), "nothing was checked") {
		t.Fatalf("VerifyRemote = %+v, %v; want the pass refused", rep, err)
	}
	if lost := f.lostPaths(t); len(lost) != 0 || rep.AlarmRaised {
		t.Fatalf("lost = %v, alarm raised = %t; want no record touched", lost, rep.AlarmRaised)
	}
}

// TestVerifyMirrorUnreadableCopyHidesNoDamage: a copy that stays unreadable
// takes nothing from the share of the bytes a pass re-reads, so the rotation
// still reaches a copy changed behind an unchanged size and mtime.
func TestVerifyMirrorUnreadableCopyHidesNoDamage(t *testing.T) {
	f := setupMirrorFixture(t)
	for _, name := range []string{"a", "b", "c", "d"} {
		f.write(t, name, "same size")
	}
	f.index(t)
	f.mustPush(t)
	rows, err := f.store.ListStoredRemotePaths(context.Background(), "usb")
	if err != nil {
		t.Fatal(err)
	}
	unreadable(t, f.dest(rows[0].Path))
	f.damageQuietly(t, rows[len(rows)-1].Path)

	var found []string
	for range len(rows) {
		rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
		if err == nil {
			t.Fatal("want every pass to fail on the unreadable copy")
		}
		found = append(found, rep.PathsChanged...)
	}
	if want := []string{"pics/" + rows[len(rows)-1].Path}; !slices.Equal(found, want) {
		t.Fatalf("changed = %v after %d passes, want %v", found, len(rows), want)
	}
}

// TestVerifyMirrorReadsEveryUnverifiedCopyAtOnce: once copies that could not
// be read are readable again, one pass verifies all of them.
func TestVerifyMirrorReadsEveryUnverifiedCopyAtOnce(t *testing.T) {
	f := setupMirrorFixture(t)
	names := []string{"d/a", "d/b", "d/c", "d/e"}
	for _, name := range names {
		f.write(t, name, "same size "+name)
	}
	f.index(t)
	f.mustPush(t)
	folder := f.dest("d")
	if err := os.Chmod(folder, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
	if _, err := VerifyRemote(context.Background(), f.store, f.pair.Destination); err == nil {
		t.Skip("this user reads every folder")
	}
	if err := os.Chmod(folder, 0o755); err != nil {
		t.Fatal(err)
	}

	f.verify(t)
	for _, name := range names {
		f.requireVerified(t, name, true)
	}
}

// TestVerifyMirrorUnreadableCopyLowersItsVolumesEvidence: a copy a pass
// could not read demotes its volume's evidence, without any finding beside
// it.
func TestVerifyMirrorUnreadableCopyLowersItsVolumesEvidence(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	if comps := volumeComponents(t, f.store, "usb"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodFingerprint {
		t.Fatalf("vector after the push = %+v, want fingerprint-verified", comps)
	}
	unreadable(t, f.dest("a.txt"))

	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err == nil || !rep.Clean() {
		t.Fatalf("VerifyRemote = %+v, %v; want a failed pass without a finding", rep, err)
	}
	if comps := volumeComponents(t, f.store, "usb"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodPresenceSize {
		t.Fatalf("vector after the failed read = %+v, want presence+size", comps)
	}
}

// damageQuietly flips the case of the copy of rel and keeps its size and
// mtime, which only a re-read can tell.
func (f *mirrorFixture) damageQuietly(t *testing.T, rel string) {
	t.Helper()
	p := f.dest(rel)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.ToUpper(f.readDest(t, rel))), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyMirrorKeepsTheAlarmWhileALostCopyIsNowhereElse: a pass that
// finds nothing new leaves the alarm standing while a lost copy's content is
// nowhere on the destination and no push can write it.
func TestVerifyMirrorKeepsTheAlarmWhileALostCopyIsNowhereElse(t *testing.T) {
	losses := map[string]func(t *testing.T, f *mirrorFixture) string{
		"offloaded file": func(t *testing.T, f *mirrorFixture) string {
			f.offload(t, "a.txt")
			return f.dest("a.txt")
		},
		"old version in the history folder": func(t *testing.T, f *mirrorFixture) string {
			f.write(t, "a.txt", "second")
			f.index(t)
			displaced := f.mustPush(t)
			return f.onDisk(historyName("pics", displaced.RunID, "a.txt"))
		},
	}
	for name, prepare := range losses {
		t.Run(name, func(t *testing.T) {
			f := setupMirrorFixture(t)
			f.write(t, "a.txt", "first")
			f.write(t, "b.txt", "beta")
			f.index(t)
			f.mustPush(t)
			copyPath := prepare(t, f)
			if err := os.Remove(copyPath); err != nil {
				t.Fatal(err)
			}
			if rep := f.verify(t); !rep.AlarmRaised {
				t.Fatalf("rep = %+v, want the alarm raised", rep)
			}
			f.mustPush(t)

			rep := f.verify(t)
			if !rep.Clean() || rep.AlarmCleared || rep.AlarmKept == "" {
				t.Errorf("rep = %+v, want a clean pass that keeps the alarm", rep)
			}
			if _, err := f.store.GetDestinationAlarm(context.Background(), "usb"); err != nil {
				t.Errorf("standing alarm: %v", err)
			}
		})
	}
}

// TestVerifyMirrorClearsTheAlarmOnceTheContentIsSafeAgain: a lost copy no
// longer holds the alarm once a push wrote it again, or while the destination
// holds its content elsewhere.
func TestVerifyMirrorClearsTheAlarmOnceTheContentIsSafeAgain(t *testing.T) {
	cases := map[string]struct {
		files   []string
		recover func(t *testing.T, f *mirrorFixture)
	}{
		"restored and pushed again": {[]string{"a.txt"}, func(t *testing.T, f *mirrorFixture) {
			f.write(t, "a.txt", "first")
			f.index(t)
			f.mustPush(t)
		}},
		"held at another path": {[]string{"a.txt", "twin.txt"}, func(*testing.T, *mirrorFixture) {}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := setupMirrorFixture(t)
			for _, file := range c.files {
				f.write(t, file, "first")
			}
			f.write(t, "b.txt", "beta")
			f.index(t)
			f.mustPush(t)
			for _, file := range c.files {
				f.offload(t, file)
			}
			if err := os.Remove(f.dest("a.txt")); err != nil {
				t.Fatal(err)
			}
			if rep := f.verify(t); !rep.AlarmRaised {
				t.Fatalf("rep = %+v, want the alarm raised", rep)
			}
			c.recover(t, f)

			if rep := f.verify(t); !rep.AlarmCleared || rep.AlarmKept != "" {
				t.Errorf("rep = %+v, want the alarm cleared", rep)
			}
		})
	}
}

// TestVerifyMirrorSaysWhyTheAlarmStaysWithNothingLeftToCheck: a mirror whose
// only copy is lost still says why it is in alarm.
func TestVerifyMirrorSaysWhyTheAlarmStaysWithNothingLeftToCheck(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alone")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "a.txt")
	if err := os.Remove(f.dest("a.txt")); err != nil {
		t.Fatal(err)
	}
	if rep := f.verify(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the alarm raised", rep)
	}

	if rep := f.verify(t); rep.Paths != 0 || rep.AlarmKept == "" {
		t.Errorf("rep = %+v, want no recorded copy and the alarm kept", rep)
	}
}

// offloadedMirror is a pushed mirror of two files with a.txt offloaded, so
// that its copy is the only one.
func offloadedMirror(t *testing.T) *mirrorFixture {
	t.Helper()
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	f.offload(t, "a.txt")
	return f
}

func (f *mirrorFixture) loseOnlyCopy(t *testing.T) {
	t.Helper()
	if err := os.Remove(f.dest("a.txt")); err != nil {
		t.Fatal(err)
	}
}

// passUpToItsOutcome runs a mirror verify pass and leaves its outcome to be
// recorded.
func (f *mirrorFixture) passUpToItsOutcome(t *testing.T) RemoteVerifyReport {
	t.Helper()
	ctx := context.Background()
	runID, err := f.store.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.ListStoredRemotePaths(ctx, "usb")
	if err != nil {
		t.Fatal(err)
	}
	rep := RemoteVerifyReport{Destination: "usb", RunID: runID}
	pass := &mirrorPass{s: f.store, dest: f.pair.Destination, rep: &rep, lostIn: map[int64]bool{}}
	if err := pass.run(ctx, rows, nil); err != nil {
		t.Fatal(err)
	}
	return rep
}

// TestVerifyMirrorLossStandsWithoutARecordedOutcome: a pass interrupted after
// it marked a copy, with nothing recorded at its end, leaves the alarm, the
// demoted evidence and a red status, and the next pass names the copy and keeps
// all three.
func TestVerifyMirrorLossStandsWithoutARecordedOutcome(t *testing.T) {
	ctx := context.Background()
	f := offloadedMirror(t)
	f.loseOnlyCopy(t)
	if rep := f.passUpToItsOutcome(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the alarm raised", rep)
	}
	wantRed := func() {
		t.Helper()
		report, err := status.Build(ctx, f.store, &config.Config{
			Volumes:      map[string]*config.Volume{"pics": f.pair.Volume},
			Destinations: map[string]*config.Destination{"usb": f.pair.Destination},
		})
		if err != nil || len(report.Volumes) != 1 || report.Volumes[0].Level() != status.LevelCritical {
			t.Fatalf("status = %+v, %v; want one red volume", report.Volumes, err)
		}
		if comps := volumeComponents(t, f.store, "usb"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodPresenceSize {
			t.Fatalf("vector = %+v, want presence+size", comps)
		}
	}
	wantRed()
	if rep := f.verifyNames(t, "pics/a.txt"); rep.AlarmCleared {
		t.Errorf("next pass = %+v, want the alarm kept", rep)
	}
	wantRed()
}

// execIndex runs a statement on the fixture's index database, past the store.
func (f *mirrorFixture) execIndex(t *testing.T, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyMirrorEvidenceStaysDemotedForALostCopy: the evidence is demoted
// before the copy is marked, so a pass stopped in between leaves the copy for
// the next one to find, and demoted again at the end of the pass, after a push
// that judged the volume before the mark and advances it behind it.
func TestVerifyMirrorEvidenceStaysDemotedForALostCopy(t *testing.T) {
	cases := map[string]string{
		"stopped at the demotion": `CREATE TRIGGER hook BEFORE UPDATE ON destination_run_ids
			BEGIN SELECT RAISE(ABORT, 'interrupted'); END`,
		"advanced by a push after the mark": `CREATE TRIGGER hook AFTER UPDATE OF state ON remote_paths
			BEGIN UPDATE destination_run_ids SET verify_method = 'fingerprint-verified'; END`,
	}
	for name, hook := range cases {
		t.Run(name, func(t *testing.T) {
			f := setupMirrorFixture(t)
			f.write(t, "a.txt", "first")
			f.index(t)
			f.mustPush(t)
			if err := os.Remove(f.dest("a.txt")); err != nil {
				t.Fatal(err)
			}
			f.execIndex(t, hook)
			_, _ = VerifyRemote(context.Background(), f.store, f.pair.Destination)
			f.execIndex(t, "DROP TRIGGER hook")
			f.verify(t)

			if _, err := f.store.GetDestinationAlarm(context.Background(), "usb"); err != nil {
				t.Errorf("alarm = %v, want it standing", err)
			}
			if comps := volumeComponents(t, f.store, "usb"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodPresenceSize {
				t.Errorf("vector = %+v, want presence+size", comps)
			}
		})
	}
}

// TestVerifyMirrorAcknowledgedLossStaysQuiet: after `verify clear-alarm`, a clean pass
// raises nothing for a copy whose file was deleted here on purpose.
func TestVerifyMirrorAcknowledgedLossStaysQuiet(t *testing.T) {
	ctx := context.Background()
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	if err := os.Remove(filepath.Join(f.src, "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.index(t)
	f.loseOnlyCopy(t)
	found := f.verify(t)
	if !found.AlarmRaised {
		t.Fatalf("rep = %+v, want the alarm raised", found)
	}
	if _, err := f.store.AcknowledgeDestinationAlarm(ctx, "usb", "tester", 0); err != nil {
		t.Fatalf("verify clear-alarm: %v", err)
	}

	if rep := f.verify(t); !rep.Clean() || rep.AlarmRaised || rep.AlarmKept != "" {
		t.Errorf("rep = %+v, want a clean pass without an alarm", rep)
	}
	if _, err := f.store.GetDestinationAlarm(ctx, "usb"); !store.IsNotFound(err) {
		t.Errorf("alarm = %v, want none", err)
	}
}

// TestVerifyMirrorKeepsTheAlarmUntilEveryLostCopyIsWritten: the alarm ends
// once a push has written each lost copy again. A push that fails, or ends
// partial, before it wrote one ends nothing.
func TestVerifyMirrorKeepsTheAlarmUntilEveryLostCopyIsWritten(t *testing.T) {
	f := setupMirrorFixture(t)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		f.write(t, name, "content of "+name)
	}
	f.index(t)
	f.mustPush(t)
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.Remove(f.dest(name)); err != nil {
			t.Fatal(err)
		}
	}
	if rep := f.verify(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the alarm raised", rep)
	}
	wantKept := func(lacking string) {
		t.Helper()
		if rep := f.verify(t); !rep.Clean() || rep.AlarmCleared || !strings.Contains(rep.AlarmKept, lacking) {
			t.Fatalf("rep = %+v, want the alarm kept, naming %q", rep, lacking)
		}
	}
	source := func(name string) string { return filepath.Join(f.src, name) }
	pushWithout := func(names ...string) {
		t.Helper()
		for _, name := range names {
			unreadable(t, source(name))
		}
		rep, err := f.push(t, Options{})
		if err == nil && rep.Status == store.RunStatusSuccess {
			t.Fatalf("push without %v = %+v, want it failed or partial", names, rep)
		}
		for _, name := range names {
			if err := os.Chmod(source(name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	pushWithout("a.txt", "b.txt")
	wantKept(`lacks "pics/a.txt", "pics/b.txt": `)
	pushWithout("b.txt")
	wantKept(`lacks "pics/b.txt": `)
	f.mustPush(t)
	if rep := f.verify(t); !rep.AlarmCleared || rep.AlarmKept != "" {
		t.Errorf("rep = %+v, want the alarm cleared", rep)
	}
}

// TestVerifyMirrorCountsACopyLostTwiceOnce: a copy lost, written again and lost
// again is one the mirror lacks.
func TestVerifyMirrorCountsACopyLostTwiceOnce(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "first")
	f.index(t)
	f.mustPush(t)
	for range 2 {
		f.mustPush(t)
		if err := os.Remove(f.dest("a.txt")); err != nil {
			t.Fatal(err)
		}
		f.verify(t)
	}

	if rep := f.verify(t); !strings.Contains(rep.AlarmKept, `lacks "pics/a.txt": `) {
		t.Errorf("kept = %q, want the one copy named", rep.AlarmKept)
	}
}

// TestLostCopiesReasonNamesTenCurrentCopiesFirst: the line lists current
// versions before old ones, and counts what is over ten.
func TestLostCopiesReasonNamesTenCurrentCopiesFirst(t *testing.T) {
	copyAt := func(volume, path string, displacedRun int64) store.StoredRemotePath {
		r := store.StoredRemotePath{Volume: volume}
		r.Path = path
		r.DisplacedRunID = sql.NullInt64{Int64: displacedRun, Valid: displacedRun != 0}
		return r
	}
	lost := []store.StoredRemotePath{copyAt("docs", "old.txt", 3)}
	for i := range 11 {
		lost = append(lost, copyAt("pics", fmt.Sprintf("%02d.txt", i), 0))
	}

	got := lostCopiesReason("usb", lost)
	for _, want := range []string{`lacks "pics/00.txt", `, `"pics/09.txt", and 2 more: `, "`squirrel sync pics --to usb`"} {
		if !strings.Contains(got, want) {
			t.Errorf("reason %q lacks %q", got, want)
		}
	}
}

// TestOffloadNeverCountsALostMirrorCopy: between the mark and the next push,
// a file whose content the mirror holds nowhere is kept, and one it still
// holds at another path counts.
func TestOffloadNeverCountsALostMirrorCopy(t *testing.T) {
	f := setupMirrorFixture(t)
	for name, content := range map[string]string{
		"a.txt": "both copies lost", "b.txt": "both copies lost",
		"c.txt": "one copy lost", "d.txt": "one copy lost",
		"e.txt": "intact",
	} {
		f.write(t, name, content)
	}
	f.index(t)
	f.mustPush(t)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.Remove(f.dest(name)); err != nil {
			t.Fatal(err)
		}
	}
	f.passUpToItsOutcome(t)

	res, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"}, Require: []string{"usb"}, DryRun: true,
		RequireDests: declared(f.pair.Destination), Looks: takenAsRecorded(declared(f.pair.Destination)),
	})
	if err != nil {
		t.Fatal(err)
	}
	var counted []string
	for _, r := range res.Results {
		if r.Outcome == offload.OutcomeOffloaded {
			counted = append(counted, r.Path)
		}
	}
	if want := []string{"c.txt", "d.txt", "e.txt"}; !slices.Equal(counted, want) {
		t.Errorf("offload counts %v, want %v", counted, want)
	}
}
