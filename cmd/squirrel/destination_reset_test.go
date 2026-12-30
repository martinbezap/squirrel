package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// writeResetConfig writes a config with one local destination "arch" and a
// db path, returning the config path and the db path.
func writeResetConfig(t *testing.T) (configPath, dbPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "index.db")
	destDir := filepath.Join(dir, "arch")
	body := fmt.Sprintf("db = %q\n\n[destinations.arch]\ntype = \"local\"\nformat = \"mirror\"\nroot = %q\n", dbPath, destDir)
	configPath = writeCheckConfig(t, body)
	return configPath, dbPath
}

// seedResetVector opens the fixture DB directly and records one durability
// vector component for destination, so the reset has something to clear.
func seedResetVector(t *testing.T, dbPath, destination string) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer s.Close()
	v, err := s.GetOrCreateVolume(ctx, "/v")
	if err != nil {
		t.Fatalf("GetOrCreateVolume: %v", err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, destination, self.ID, 5, store.VerifyMethodKopia, false); err != nil {
		t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
	}
}

// resetVectorCount reports how many vector components destination still has.
func resetVectorCount(t *testing.T, dbPath, destination string) int {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer s.Close()
	v, err := s.GetOrCreateVolume(ctx, "/v")
	if err != nil {
		t.Fatalf("GetOrCreateVolume: %v", err)
	}
	vec, err := s.ListDestinationRunIDs(ctx, v.ID, destination)
	if err != nil {
		t.Fatalf("ListDestinationRunIDs: %v", err)
	}
	return len(vec)
}

// TestCLIDestinationResetUnknown: a destination not in config is refused
// before the store is touched.
func TestCLIDestinationResetUnknown(t *testing.T) {
	cfgPath, _ := writeResetConfig(t)
	out, err := runCLIExpectErr(t, "--config", cfgPath, "destination", "reset", "ghost", "--yes")
	if !strings.Contains(out, "unknown destination") && !strings.Contains(err.Error(), "unknown destination") {
		t.Fatalf("expected unknown-destination error, got out=%q err=%v", out, err)
	}
}

// TestCLIDestinationResetNothing: a configured destination with no recorded
// state reports "nothing to reset" affirmatively and mints no run.
func TestCLIDestinationResetNothing(t *testing.T) {
	cfgPath, _ := writeResetConfig(t)
	out := runCLI(t, "--config", cfgPath, "destination", "reset", "arch", "--yes")
	if !strings.Contains(out, "nothing to reset") {
		t.Fatalf("expected nothing-to-reset message:\n%s", out)
	}
}

// TestCLIDestinationResetDryRun: --dry-run previews the counts and clears
// nothing.
func TestCLIDestinationResetDryRun(t *testing.T) {
	cfgPath, dbPath := writeResetConfig(t)
	seedResetVector(t, dbPath, "arch")

	out := runCLI(t, "--config", cfgPath, "destination", "reset", "arch", "--dry-run")
	if !strings.Contains(out, "would clear") {
		t.Fatalf("expected dry-run preview:\n%s", out)
	}
	if n := resetVectorCount(t, dbPath, "arch"); n != 1 {
		t.Fatalf("dry-run cleared state: vector count = %d, want 1", n)
	}
}

// TestCLIDestinationResetNeedsConfirmation: without --yes the command
// previews and refuses, changing nothing (principle 2: weighty change).
func TestCLIDestinationResetNeedsConfirmation(t *testing.T) {
	cfgPath, dbPath := writeResetConfig(t)
	seedResetVector(t, dbPath, "arch")

	out, err := runCLIExpectErr(t, "--config", cfgPath, "destination", "reset", "arch")
	if !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected confirmation-required error, got %v", err)
	}
	if !strings.Contains(out, "this will clear") {
		t.Fatalf("expected preview before refusal:\n%s", out)
	}
	if n := resetVectorCount(t, dbPath, "arch"); n != 1 {
		t.Fatalf("refused reset still cleared state: vector count = %d, want 1", n)
	}
}

// TestCLIDestinationResetConfirmed: --yes clears the state and names the
// audit run that recorded it.
func TestCLIDestinationResetConfirmed(t *testing.T) {
	cfgPath, dbPath := writeResetConfig(t)
	seedResetVector(t, dbPath, "arch")

	out := runCLI(t, "--config", cfgPath, "destination", "reset", "arch", "--yes")
	if !strings.Contains(out, "reset destination") || !strings.Contains(out, "run ") {
		t.Fatalf("expected loud reset confirmation with run id:\n%s", out)
	}
	if n := resetVectorCount(t, dbPath, "arch"); n != 0 {
		t.Fatalf("confirmed reset left state: vector count = %d, want 0", n)
	}
}

// resetFixture is a volume "pics" whose two files were synced to the
// destination "arch" and offloaded, with a second destination "spare" in
// sync_to that has not been synced.
type resetFixture struct {
	t                  *testing.T
	configPath, dbPath string
	volumeDir, dir     string
	layout             string
	destinations       []string
	// volumes is further config for volumes besides pics.
	volumes string
}

const (
	machineSentence = "squirrel doesn't count copies on other machines here"
	forEveryVolume  = "gives up the listed files of every volume"
)

func newResetFixture(t *testing.T, layout string) *resetFixture {
	t.Helper()
	dir := t.TempDir()
	f := &resetFixture{
		t: t, dir: dir, layout: layout, destinations: []string{"arch", "spare"},
		configPath: filepath.Join(dir, "config.toml"), dbPath: filepath.Join(dir, "index.db"),
		volumeDir: filepath.Join(dir, "pics"),
	}
	if err := os.MkdirAll(f.volumeDir, 0o755); err != nil {
		t.Fatalf("mkdir volume: %v", err)
	}
	f.declare()
	if layout == "encrypted" {
		giveCheckedTestKey(t, f.configPath)
	}
	writeTestFile(t, filepath.Join(f.volumeDir, "one.txt"), "first fake file")
	writeTestFile(t, filepath.Join(f.volumeDir, "two.txt"), "second fake file")
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "arch", "--init")
	f.run("offload", "pics", ".")
	return f
}

// declare writes the config with the volume, which syncs to the machines too.
func (f *resetFixture) declare(machines ...string) {
	f.t.Helper()
	syncTo := slices.Clone(f.destinations)
	var nodes string
	for _, name := range machines {
		if !slices.Contains(syncTo, name) {
			syncTo = append(syncTo, name)
		}
		nodes += fmt.Sprintf("\n[nodes.%s]\nendpoint = \"https://%s.invalid:8443\"\n[nodes.%s.auth]\nbearer = \"test-token\"\n", name, name, name)
	}
	quoted := make([]string, len(syncTo))
	for i, name := range syncTo {
		quoted[i] = strconv.Quote(name)
	}
	f.writeConfig(fmt.Sprintf("[volumes.pics]\npath = %q\nsync_to = [%s]\noffload_requires = [\"arch\"]\noffload_min_age = \"0s\"\n%s%s",
		f.volumeDir, strings.Join(quoted, ", "), f.volumes, nodes))
}

func (f *resetFixture) writeConfig(volume string) {
	f.t.Helper()
	body := fmt.Sprintf("db = %q\n\n%s", f.dbPath, volume)
	for _, name := range f.destinations {
		body += fmt.Sprintf("\n[destinations.%s]\ntype = \"local\"\nroot = %q\n", name, filepath.Join(f.dir, name))
		body += fmt.Sprintf("format = %q\n", f.layout)
	}
	writeTestFile(f.t, f.configPath, body)
}

func (f *resetFixture) run(args ...string) string {
	f.t.Helper()
	return runCLI(f.t, append([]string{"--config", f.configPath}, args...)...)
}

// refused runs a reset of arch that has to fail for the offloaded files and
// leave the recorded state as it was.
func (f *resetFixture) refused(args ...string) string {
	f.t.Helper()
	before := f.recorded()
	out, err := runCLIExpectErr(f.t, append([]string{"--config", f.configPath, "destination", "reset", "arch"}, args...)...)
	if !strings.Contains(err.Error(), "offloaded file(s)") || !strings.Contains(err.Error(), "--forget-offloaded") {
		f.t.Fatalf("want the offloaded-files refusal, got %v\n%s", err, out)
	}
	if after := f.recorded(); after != before {
		f.t.Fatalf("a refused reset changed the recorded state: %+v, was %+v", after, before)
	}
	return out
}

func (f *resetFixture) store() *store.Store {
	f.t.Helper()
	s, err := store.Open(f.dbPath)
	if err != nil {
		f.t.Fatalf("store.Open: %v", err)
	}
	f.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (f *resetFixture) recorded() store.DestinationResetCounts {
	f.t.Helper()
	counts, err := f.store().CountDestinationRecordedState(context.Background(), "arch")
	if err != nil {
		f.t.Fatalf("CountDestinationRecordedState: %v", err)
	}
	return counts
}

// offloadFromBoth restores the files, pushes them to spare too and offloads
// them again.
func (f *resetFixture) offloadFromBoth() {
	f.t.Helper()
	f.run("restore", "pics", "--from", "arch", "--in-place")
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "arch")
	f.run("sync", "pics", "--to", "spare", "--init")
	if out := f.run("offload", "pics", "."); !strings.Contains(out, "offloaded=2") {
		f.t.Fatalf("offload after the second push:\n%s", out)
	}
}

var resetLayouts = []string{"encrypted", "mirror"}

func TestCLIDestinationResetRefusesToForgetOffloadedFiles(t *testing.T) {
	for _, layout := range resetLayouts {
		t.Run(layout, func(t *testing.T) {
			f := newResetFixture(t, layout)
			for _, args := range [][]string{{"--yes"}, nil} {
				out := f.refused(args...)
				for _, want := range []string{"2 offloaded file(s), 31 B", "volume pics", "one.txt", "two.txt", "squirrel restore pics --from arch --in-place", "squirrel index pics"} {
					if !strings.Contains(out, want) {
						t.Fatalf("reset %v lacks %q:\n%s", args, want, out)
					}
				}
			}
		})
	}
}

func TestCLIDestinationResetAfterTheNamedRestore(t *testing.T) {
	for _, layout := range resetLayouts {
		t.Run(layout, func(t *testing.T) {
			f := newResetFixture(t, layout)
			var ran int
			for line := range strings.SplitSeq(f.refused("--yes"), "\n") {
				if command, ok := strings.CutPrefix(line, "  squirrel "); ok {
					f.run(strings.Fields(command)...)
					ran++
				}
			}
			if ran != 3 {
				t.Fatalf("ran %d named commands, want index, restore and index", ran)
			}
			if out := f.run("destination", "reset", "arch", "--yes"); !strings.Contains(out, "reset destination") {
				t.Fatalf("reset after the restore:\n%s", out)
			}
		})
	}
}

func TestCLIDestinationResetForgetOffloaded(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	before := f.recorded()
	if out := f.run("destination", "reset", "arch", "--dry-run", "--forget-offloaded"); !strings.Contains(out, "one.txt") {
		t.Fatalf("forced dry run lacks the files:\n%s", out)
	}
	_, err := runCLIExpectErr(t, "--config", f.configPath, "destination", "reset", "arch", "--forget-offloaded")
	if !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("forced reset without --yes: %v", err)
	}
	if after := f.recorded(); after != before {
		t.Fatalf("an unconfirmed reset changed the recorded state: %+v, was %+v", after, before)
	}
	out := f.run("destination", "reset", "arch", "--yes", "--forget-offloaded")
	if !strings.Contains(out, "one.txt") || !strings.Contains(out, "reset destination") || !strings.Contains(out, "only copy") {
		t.Fatalf("forced reset output:\n%s", out)
	}
	writeTestFile(t, filepath.Join(f.volumeDir, "three.txt"), "third fake file")
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "arch")
	f.run("destination", "reset", "arch", "--yes")
}

func TestCLIDestinationResetDryRunNamesOffloadedFiles(t *testing.T) {
	f := newResetFixture(t, "mirror")
	before := f.recorded()
	out := f.run("destination", "reset", "arch", "--dry-run")
	for _, want := range []string{"one.txt", "would refuse", "--forget-offloaded"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry run lacks %q:\n%s", want, out)
		}
	}
	if after := f.recorded(); after != before {
		t.Fatalf("a dry run changed the recorded state: %+v, was %+v", after, before)
	}
}

// TestCLIDestinationResetWithAnotherHolder: files that a second destination
// received and proved before the offload don't hold a reset back.
func TestCLIDestinationResetWithAnotherHolder(t *testing.T) {
	for _, layout := range resetLayouts {
		t.Run(layout, func(t *testing.T) {
			f := newResetFixture(t, layout)
			f.offloadFromBoth()
			f.run("destination", "reset", "arch", "--yes")
		})
	}
}

// TestCLIDestinationResetDestinationAddedAfterOffload: a destination synced
// only after the offload never got the files.
func TestCLIDestinationResetDestinationAddedAfterOffload(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	writeTestFile(t, filepath.Join(f.volumeDir, "three.txt"), "third fake file")
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "spare", "--init")
	f.refused("--yes")
}

func TestCLIDestinationResetVolumeNotInConfig(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	f.writeConfig("")
	out := f.refused("--yes")
	for _, want := range []string{"declare [volumes.pics]", fmt.Sprintf("path = %q", f.volumeDir), `sync_to = ["arch"]`} {
		if !strings.Contains(out, want) {
			t.Fatalf("refusal lacks %q:\n%s", want, out)
		}
	}
}

// TestCLIDestinationResetCountsNoMachine: a copy on a machine the volume syncs
// to leaves the file unheld, and the way out names that machine.
func TestCLIDestinationResetCountsNoMachine(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	if out := f.refused("--yes"); strings.Contains(out, machineSentence) {
		t.Fatalf("a volume without a machine got the sentence:\n%s", out)
	}
	f.seedPeerPush("nas")
	f.seedPeerPush("attic")
	f.declare("nas", "attic")
	const want = `check that "attic" or "nas" has the files of volume "pics"`
	for _, out := range []string{f.refused("--yes"), f.run("destination", "reset", "arch", "--dry-run")} {
		if !strings.Contains(out, want) || !strings.Contains(out, forEveryVolume) {
			t.Fatalf("way out lacks the machines:\n%s", out)
		}
	}
	f.run("destination", "reset", "arch", "--yes", "--forget-offloaded")
}

// TestCLIDestinationResetNamesMachinesPerVolume: of two listed volumes, the one
// that syncs to a machine gets the sentence.
func TestCLIDestinationResetNamesMachinesPerVolume(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	docs := filepath.Join(f.dir, "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(docs, "note.txt"), "fake note")
	f.volumes = fmt.Sprintf("\n[volumes.docs]\npath = %q\nsync_to = [\"arch\"]\noffload_requires = [\"arch\"]\noffload_min_age = \"0s\"\n", docs)
	f.declare()
	f.run("index", "docs")
	f.run("sync", "docs", "--to", "arch", "--init")
	if out := f.run("offload", "docs", "."); !strings.Contains(out, "offloaded=1") {
		t.Fatalf("offload of docs:\n%s", out)
	}
	f.declare("nas")

	out := f.refused("--yes")
	if strings.Count(out, machineSentence) != 1 || !strings.Contains(out, `has the files of volume "pics"`) {
		t.Fatalf("want the sentence for pics alone:\n%s", out)
	}
	if !strings.Contains(out, "squirrel restore docs --from arch --in-place") {
		t.Fatalf("way out lacks the second volume:\n%s", out)
	}
	if !strings.Contains(out, forEveryVolume) {
		t.Fatalf("the volume without a machine took back the closing line:\n%s", out)
	}
}

// TestCLIDestinationResetCountsNoReusedName: a destination that became a machine
// keeps its records under the name, and they hold nothing.
func TestCLIDestinationResetCountsNoReusedName(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	f.offloadFromBoth()
	if out := f.run("destination", "reset", "arch", "--dry-run"); strings.Contains(out, "would refuse") {
		t.Fatalf("spare's record doesn't count as a destination:\n%s", out)
	}
	f.destinations = []string{"arch"}
	f.declare("spare")
	if out, want := f.refused("--yes"), `check that "spare" has the files`; !strings.Contains(out, want) {
		t.Fatalf("refusal lacks %q:\n%s", want, out)
	}
}

// seedPeerPush records a verified push of the volume to the peer.
func (f *resetFixture) seedPeerPush(peer string) {
	f.t.Helper()
	ctx := context.Background()
	s := f.store()
	v, err := s.GetOrCreateVolume(ctx, f.volumeDir)
	if err != nil {
		f.t.Fatalf("GetOrCreateVolume: %v", err)
	}
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		f.t.Fatalf("GetSelfNode: %v", err)
	}
	run, blocker, err := s.BeginSyncRunIfClear(ctx, peerRunSpec(f.t, s, v.ID, peer))
	if err != nil || blocker != nil {
		f.t.Fatalf("BeginSyncRunIfClear: err=%v blocker=%+v", err, blocker)
	}
	if err := s.FinishRun(ctx, run, store.RunStatusSuccess, "", 0); err != nil {
		f.t.Fatalf("FinishRun: %v", err)
	}
	if err := s.UpsertDestinationRunIDVerified(ctx, v.ID, peer, self.ID, run, store.VerifyMethodPeer, false); err != nil {
		f.t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
	}
}

// TestCLIDestinationResetListsEveryPathInADryRun: other runs list the first
// five paths of a volume.
func TestCLIDestinationResetListsEveryPathInADryRun(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	names := []string{"one.txt", "two.txt"}
	for i := range 5 {
		name := fmt.Sprintf("more%d.txt", i)
		writeTestFile(t, filepath.Join(f.volumeDir, name), "fake content of "+name)
		names = append(names, name)
	}
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "arch")
	if out := f.run("offload", "pics", "."); !strings.Contains(out, "offloaded=5") {
		t.Fatalf("offload of the further files:\n%s", out)
	}
	listed := func(out string) (n int) {
		for _, name := range names {
			if strings.Contains(out, "    "+name+"\n") {
				n++
			}
		}
		return n
	}

	if out := f.run("destination", "reset", "arch", "--dry-run"); listed(out) != 7 || strings.Contains(out, "more\n") || strings.Contains(out, "… and") {
		t.Fatalf("a dry run lists every path:\n%s", out)
	}
	if out := f.refused("--yes"); listed(out) != 5 || !strings.Contains(out, "… and 2 more; --dry-run lists all of them\n") {
		t.Fatalf("a refusal lists five and points at --dry-run:\n%s", out)
	}
	if out := f.run("destination", "reset", "arch", "--yes", "--forget-offloaded"); listed(out) != 5 || !strings.Contains(out, "… and 2 more\n") {
		t.Fatalf("a reset lists five, with the records gone:\n%s", out)
	}
}

// TestCLIDestinationResetCountsUnrecordedOffloadedFiles: a destination renamed
// onto the same packed root has no record of what was offloaded under its old
// name, and says how many files that leaves unproven.
func TestCLIDestinationResetCountsUnrecordedOffloadedFiles(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	renamed := strings.NewReplacer(`[destinations.arch]`, `[destinations.moved]`, `"arch"`, `"moved"`).Replace(string(body))
	writeTestFile(t, f.configPath, renamed)
	writeTestFile(t, filepath.Join(f.volumeDir, "three.txt"), "third fake file")
	f.run("index", "pics")
	f.run("sync", "pics", "--to", "moved", "--init")

	want := `2 offloaded file(s) are not recorded on "moved", and no other destination is proven to hold them; this reset changes nothing for them.`
	for _, flag := range []string{"--dry-run", "--yes"} {
		if out := f.run("destination", "reset", "moved", flag); !strings.Contains(out, want) {
			t.Fatalf("reset %s lacks %q:\n%s", flag, want, out)
		}
	}
}

// TestCLIDestinationResetNamesTheMissingSyncTo: a volume that no longer syncs
// to the destination needs it back to restore from it.
func TestCLIDestinationResetNamesTheMissingSyncTo(t *testing.T) {
	f := newResetFixture(t, "encrypted")
	f.writeConfig(fmt.Sprintf("[volumes.pics]\npath = %q\nsync_to = [\"spare\"]\n", f.volumeDir))
	if out, want := f.refused("--yes"), `add "arch" to sync_to of volume "pics"`; !strings.Contains(out, want) {
		t.Fatalf("refusal lacks %q:\n%s", want, out)
	}
}

// TestCLIDestinationResetNamesAFolderThatIsAway: a path without the volume's
// marker gets the way back for a lost folder, and that way restores every file.
func TestCLIDestinationResetNamesAFolderThatIsAway(t *testing.T) {
	const away = `isn't the folder of volume "pics" at the moment`
	for name, replace := range map[string]func(path string) error{
		"missing": func(string) error { return nil },
		"empty":   func(path string) error { return os.Mkdir(path, 0o755) },
		"another volume's": func(path string) error {
			if err := os.Mkdir(path, 0o755); err != nil {
				return err
			}
			return volmark.Write(path, volmark.Marker{Volume: "other"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newResetFixture(t, "encrypted")
			if out := f.refused("--yes"); strings.Contains(out, away) {
				t.Fatalf("refusal doubts a folder that is there:\n%s", out)
			}
			if err := os.RemoveAll(f.volumeDir); err != nil {
				t.Fatal(err)
			}
			if err := replace(f.volumeDir); err != nil {
				t.Fatal(err)
			}
			if out := f.refused("--yes"); !strings.Contains(out, away) || !strings.Contains(out, "--to <new folder>") {
				t.Fatalf("refusal says nothing of the folder:\n%s", out)
			}
			restored := filepath.Join(f.dir, "restored")
			f.run("restore", "pics", "--from", "arch", "--to", restored)
			if err := os.RemoveAll(f.volumeDir); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(restored, f.volumeDir); err != nil {
				t.Fatal(err)
			}
			f.run("index", "pics")
			f.run("destination", "reset", "arch", "--yes")
		})
	}
}

// TestCLIDestinationResetNamesALostCopy: a copy that verify marked lost is
// still the only record of where the file went.
func TestCLIDestinationResetNamesALostCopy(t *testing.T) {
	f := newResetFixture(t, "mirror")
	if err := os.Remove(filepath.Join(f.dir, "arch", "pics", "one.txt")); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLIExpectErr(t, "--config", f.configPath, "verify", "arch"); err == nil {
		t.Fatalf("verify passed over a deleted copy:\n%s", out)
	}
	if out := f.refused("--yes"); !strings.Contains(out, "one.txt") {
		t.Fatalf("refusal lacks the lost file:\n%s", out)
	}
}
