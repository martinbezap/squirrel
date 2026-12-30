package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

func TestVerifyUnknownDestination(t *testing.T) {
	fx := writeSyncFixture(t)
	_, err := runCLIExpectErr(t, "verify", "nope", "--config", fx.configPath)
	if !strings.Contains(err.Error(), `unknown destination "nope"`) {
		t.Fatalf("err = %v, want unknown destination", err)
	}
}

// TestVerifyMirrorWithNothingRecorded: a local mirror is verifiable, and a
// pass over one with nothing recorded yet succeeds.
func TestVerifyMirrorWithNothingRecorded(t *testing.T) {
	fx := writeSyncFixture(t)
	t.Setenv("PATH", t.TempDir())
	out := runCLI(t, "verify", "scratch", "--config", fx.configPath)
	if !strings.Contains(out, "verify scratch: nothing recorded to verify") {
		t.Fatalf("output = %q, want the empty summary", out)
	}
}

// TestVerifyTargetNamesRefusesKopia: squirrel keeps no records of what kopia
// stored, so naming a kopia repository is refused, and a config holding only
// such repositories has no verify targets.
func TestVerifyTargetNamesRefusesKopia(t *testing.T) {
	cfg := &config.Config{Path: "squirrel.toml", Destinations: map[string]*config.Destination{
		"vault": {Name: "vault", Type: "kopia"},
	}}
	if _, err := verifyTargetNames(cfg, "vault"); err == nil || !strings.Contains(err.Error(), "kopia repository") {
		t.Fatalf("err = %v, want a kopia refusal", err)
	}
	if _, err := verifyTargetNames(cfg, ""); err == nil || !strings.Contains(err.Error(), "no verifiable destinations") {
		t.Fatalf("err = %v, want no-destinations refusal", err)
	}
}

// TestPrintVerifyReportErrorSuppressesSummary: when the pass errored
// before producing object counts, the report shows only the error on
// stderr — never the misleading "no recorded objects" summary.
func TestPrintVerifyReportErrorSuppressesSummary(t *testing.T) {
	var out, errOut strings.Builder
	printVerifyReport(&out, &errOut, sync.RemoteVerifyReport{Destination: "offsite"}, errors.New("transport exploded"))
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty on an error run", out.String())
	}
	if !strings.Contains(errOut.String(), "transport exploded") {
		t.Fatalf("stderr = %q, want the error surfaced", errOut.String())
	}
}

// TestPrintVerifyReportCleanEmptyShowsSummary: a clean run with no
// recorded objects still prints its summary line.
func TestPrintVerifyReportCleanEmptyShowsSummary(t *testing.T) {
	var out, errOut strings.Builder
	printVerifyReport(&out, &errOut, sync.RemoteVerifyReport{Destination: "offsite"}, nil)
	if !strings.Contains(out.String(), "nothing recorded to verify") {
		t.Fatalf("stdout = %q, want the no-objects summary on a clean run", out.String())
	}
}

// TestPrintVerifyReportShowsTheAlarmBesideAnError: a pass that raised the
// alarm and then failed on an unreadable file still says that it did.
func TestPrintVerifyReportShowsTheAlarmBesideAnError(t *testing.T) {
	var out, errOut strings.Builder
	rep := sync.RemoteVerifyReport{Destination: "offsite", PathsMissing: []string{"pics/a.txt"}, AlarmRaised: true}
	printVerifyReport(&out, &errOut, rep, errors.New("1 file(s) could not be read"))
	if !strings.Contains(errOut.String(), "ALARM offsite") {
		t.Fatalf("stderr = %q, want the raised alarm", errOut.String())
	}
}

// TestPrintVerifyReportShowsAKeptAlarmWithNothingRecorded: a pass with
// nothing left to check still says why the alarm stays.
func TestPrintVerifyReportShowsAKeptAlarmWithNothingRecorded(t *testing.T) {
	var out, errOut strings.Builder
	printVerifyReport(&out, &errOut, sync.RemoteVerifyReport{Destination: "offsite", AlarmKept: "because"}, nil)
	if !strings.Contains(out.String(), "standing alarm stays: because") {
		t.Fatalf("stdout = %q, want the kept alarm", out.String())
	}
}

// TestPrintVerifyReportCountsAMirrorWithNoStoredCopy: a pass that names lost
// copies on a mirror that stores none prints them and their count.
func TestPrintVerifyReportCountsAMirrorWithNoStoredCopy(t *testing.T) {
	var out, errOut strings.Builder
	printVerifyReport(&out, &errOut, sync.RemoteVerifyReport{Destination: "usb", RunID: 5, PathsMissing: []string{"pics/a.txt"}}, nil)
	if !strings.Contains(out.String(), "run=5 copies=0 reread=0 changed=0 missing=1") {
		t.Errorf("stdout = %q, want the counts of the pass", out.String())
	}
	if !strings.Contains(errOut.String(), "copy pics/a.txt") {
		t.Errorf("stderr = %q, want the lost copy named", errOut.String())
	}
}

// TestPrintVerifyReportNamesEachLostPathOnce: one line for the copy at a path,
// and one that counts its lost earlier versions.
func TestPrintVerifyReportNamesEachLostPathOnce(t *testing.T) {
	var out, errOut strings.Builder
	printVerifyReport(&out, &errOut, sync.RemoteVerifyReport{
		Destination: "usb", RunID: 5,
		PathsMissing: []string{"pics/b.txt", "pics/b.txt", "pics/b.txt", "pics/b.txt"},
		PathsEarlier: map[string]int{"pics/b.txt": 2},
	}, nil)
	const want = "error: copy pics/b.txt on \"usb\": recorded as stored but absent\n" +
		"error: 2 earlier versions of pics/b.txt on \"usb\" are lost\n"
	if errOut.String() != want {
		t.Errorf("stderr = %q, want %q", errOut.String(), want)
	}
}

// TestVerifyRefusedByARunningCheck: a destination that is being checked is
// left alone with a plain sentence, the others are still checked, and nothing
// is recorded against it.
func TestVerifyRefusedByARunningCheck(t *testing.T) {
	fx := writeSyncFixture(t)
	body, err := os.ReadFile(fx.configPath)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, fx.configPath, string(body)+"\n[destinations.spare]\ntype = \"local\"\nformat = \"mirror\"\nroot = \""+t.TempDir()+"\"\n")
	writeTestFile(t, filepath.Join(fx.volumeDir, "a.txt"), "alpha")
	runCLI(t, "index", "pics", "--config", fx.configPath)
	runCLI(t, "sync", "pics", "--to", "scratch", "--config", fx.configPath)

	s, err := store.Open(fx.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	lock, err := s.LockVerify("scratch")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	before, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil {
		t.Fatal(err)
	}

	out, err := runCLIExpectErr(t, "verify", "--config", fx.configPath)
	if want := "verify scratch: another check of this destination is running; wait until it has ended, then run `squirrel verify scratch` again\n"; !strings.Contains(out, want) {
		t.Errorf("output = %q, want %q", out, want)
	}
	if !strings.Contains(out, "verify spare: nothing recorded to verify") || strings.Contains(out, "ALARM") {
		t.Errorf("output = %q, want spare checked and no alarm", out)
	}
	if err.Error() != "one or more destinations or machines were not checked" {
		t.Errorf("err = %v", err)
	}
	after, err := s.ListRuns(context.Background(), store.ListRunsOpts{})
	if err != nil || len(after) != len(before) {
		t.Errorf("runs went from %d to %d (%v), want no run for a refusal", len(before), len(after), err)
	}
}
