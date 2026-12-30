package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// newMachineWithFreedFolder is a machine whose folder w syncs to "other" alone
// and keeps no file: each was pushed there, verified and freed. docs then pushed
// to backup, so that the index on backup records all of it.
func newMachineWithFreedFolder(t *testing.T, layout string, files ...string) lostMachine {
	t.Helper()
	m := newMachine(t, "layout = \"packed\"\n", "docs", "w")
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	docs, w, _ := strings.Cut(string(body), "[volumes.w]")
	other := filepath.Join(m.root, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, docs+"[volumes.w]"+strings.ReplaceAll(w, `["backup"]`, `["other"]`)+
		otherDestination("layout = \""+layout+"\"\n")(t, other))
	for _, name := range []string{"a.txt", "sub/b.txt"} {
		if !slices.Contains(files, name) {
			if err := os.Remove(filepath.Join(m.path("w"), filepath.FromSlash(name))); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, command := range [][]string{
		{"index", "docs"}, {"index", "w"}, {"sync", "w", "--init"},
		{"verify", "other"}, {"offload", "w", "."}, {"sync", "docs", "--init"},
	} {
		runCLI(t, append([]string{"--config", m.cfgPath}, command...)...)
	}
	return m
}

var notChecked = regexp.MustCompile("(?m)^  (\\S+): not checked since the index was restored from a snapshot \\S+ ago: run `squirrel verify (\\S+)`$")

// checkNotChecked asserts which destinations status names as not checked since
// the index was installed, and that each holds the report at amber.
func (m lostMachine) checkNotChecked(t *testing.T, destinations ...string) string {
	t.Helper()
	isolateConfig(t)
	out, err := runAnyway(m.args("status"))
	var got []string
	for _, line := range notChecked.FindAllStringSubmatch(out, -1) {
		if line[1] != line[2] {
			t.Errorf("the line of %s names a verify of %s", line[1], line[2])
		}
		got = append(got, line[1])
	}
	slices.Sort(got)
	if got = slices.Compact(got); !slices.Equal(got, destinations) {
		t.Errorf("not checked = %v, want %v:\n%s", got, destinations, out)
	}
	if len(destinations) > 0 && (err == nil || strings.Contains(out, "verify failed")) {
		t.Errorf("status with %v not checked (%v):\n%s", destinations, err, out)
	}
	return out
}

// checkFreedFolder asserts the colour of the folder w's own status.
func (m lostMachine) checkFreedFolder(t *testing.T, colour string, lines ...string) string {
	t.Helper()
	isolateConfig(t)
	out, _ := runAnyway(m.args("status", "w"))
	wantContains(t, out, append(lines, "["+colour+"]", "overall: "+colour)...)
	return out
}

// TestStatusAfterWholeRestoreStaysAmberUntilVerified: the folder w has every file
// freed, so nothing about it is left to prove, and nobody has looked at its
// destination since the index was lost.
func TestStatusAfterWholeRestoreStaysAmberUntilVerified(t *testing.T) {
	for _, layout := range []string{"packed", "mirror"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachineWithFreedFolder(t, layout, "a.txt", "sub/b.txt")
			m.loseIndex(t)
			runCLI(t, m.wholeRestoreArgs()...)

			m.checkFreedFolder(t, "amber", "unverified")
			m.checkNotChecked(t, "backup", "other")
			runCLI(t, m.args("verify", "backup")...)
			m.checkNotChecked(t, "other")
			runCLI(t, m.args("sync")...)
			m.checkNotChecked(t, "other")

			added := filepath.Join(m.path("w"), "c.txt")
			writeTestFile(t, added, "w gamma")
			for _, command := range [][]string{{"index", "w"}, {"sync", "w"}, {"offload", "w", "."}} {
				runCLI(t, m.args(command...)...)
			}
			if _, err := os.Stat(added); !os.IsNotExist(err) {
				t.Fatalf("offload kept %s (%v)", added, err)
			}
			m.checkFreedFolder(t, "amber", "unverified")

			runCLI(t, m.args("verify", "other")...)
			m.checkNotChecked(t)
			m.checkFreedFolder(t, "green")
		})
	}
}

// TestStatusAfterWholeRestoreAsksNoVerifyOfANewDestination: the installed index has
// no push to a destination that is first synced to after the restore.
func TestStatusAfterWholeRestoreAsksNoVerifyOfANewDestination(t *testing.T) {
	m := newMachine(t, "layout = \"packed\"\n", "docs")
	m.indexAndSync(t, "--init")
	m.loseIndex(t)
	runCLI(t, m.wholeRestoreArgs()...)

	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	added := filepath.Join(m.root, "added")
	if err := os.MkdirAll(added, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, strings.Replace(string(body), `sync_to = ["backup"]`, `sync_to = ["backup", "other"]`, 1)+
		otherDestination("layout = \"mirror\"\n")(t, added))
	runCLI(t, m.args("sync", "docs", "--to", "other", "--init")...)

	m.checkNotChecked(t, "backup")
}

// TestStatusAfterWholeRestoreAsksOnlyWhatVerifyCanCheck: verify reaches neither a
// kopia repository nor another machine, so no line asks for one.
func TestStatusAfterWholeRestoreAsksOnlyWhatVerifyCanCheck(t *testing.T) {
	m := newMachineWithOther(t, "packed", otherPeer, `["backup"]`)
	fakeKopia(t)
	body, err := os.ReadFile(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.cfgPath, strings.Replace(string(body), `sync_to = ["other",`, `sync_to = ["other", "vault",`, 1)+
		"\n[destinations.vault]\ntype = \"kopia\"\nroot = \""+filepath.Join(m.root, "repo")+"\"\npassword = \"throwaway\"\n")
	m.indexAndSync(t, "--init")
	m.lose(t)
	runCLI(t, m.wholeRestoreArgs()...)

	m.checkNotChecked(t, "backup")
	runCLI(t, m.args("verify", "backup")...)
	out := m.checkNotChecked(t)
	for _, command := range []string{"verify other", "verify vault"} {
		if strings.Contains(out, command) {
			t.Errorf("status names %q:\n%s", command, out)
		}
	}
}

// TestVerifyOverSFTPEndsTheAmberAfterWholeRestore: a mirror on a server, and a
// packed destination on a server that has since lost its hash command, where
// the pass leaves what it can't hash unchecked.
func TestVerifyOverSFTPEndsTheAmberAfterWholeRestore(t *testing.T) {
	for name, kind := range map[string]struct{ settings, verified string }{
		"mirror":                 {"layout = \"mirror\"\nencrypted = false\n", "changed=0 missing=0"},
		"without a hash command": {"layout = \"packed\"\nencrypted = false\nhash_algo = \"sha256\"\n", " unchecked=1 "},
	} {
		t.Run(name, func(t *testing.T) {
			var lost atomic.Bool
			m := newMachineWithOther(t, "packed", func(t *testing.T, dir string) string {
				return "\n[destinations.other]\n" + sftpVaultHashingWhile(t, dir, func() bool { return !lost.Load() }) + kind.settings
			}, `["backup"]`)
			m.indexAndSync(t, "--init")
			m.lose(t)
			runCLI(t, m.wholeRestoreArgs()...)
			lost.Store(name != "mirror")

			m.checkNotChecked(t, "backup", "other")
			wantContains(t, runCLI(t, m.args("verify", "other")...), kind.verified)
			m.checkNotChecked(t, "backup")
		})
	}
}

// TestVerifyAfterWholeRestoreThatFindsALoss: the finding stands as it does without a
// restore. Once it is acknowledged, a pass over the copies left ends it, and a
// tombstone for the lost file turns the folder green. Where the lost copy was
// the only one there is no pass to end the finding, and the acknowledgement
// ends it.
func TestVerifyAfterWholeRestoreThatFindsALoss(t *testing.T) {
	for name, tc := range map[string]struct {
		files      []string
		copiesLeft bool
	}{
		"one copy of two": {[]string{"a.txt", "sub/b.txt"}, true},
		"the only copy":   {[]string{"a.txt"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachineWithFreedFolder(t, "mirror", tc.files...)
			m.loseIndex(t)
			runCLI(t, m.wholeRestoreArgs()...)
			runCLI(t, m.args("verify", "backup")...)
			if err := os.Remove(filepath.Join(m.root, "other", "w", "a.txt")); err != nil {
				t.Fatal(err)
			}

			_, _ = runCLIExpectErr(t, m.args("verify", "other")...)
			m.checkFreedFolder(t, "red", "other: verify failed")
			runCLI(t, m.args("verify", "clear-alarm", "other")...)
			out := m.checkFreedFolder(t, "amber", "1 offloaded file has no proven copy (a.txt)")
			if stands := strings.Contains(out, "other: verify failed"); stands != tc.copiesLeft {
				t.Errorf("finding stands = %v, want %v:\n%s", stands, tc.copiesLeft, out)
			}

			runCLI(t, m.args("verify", "other")...)
			requireLacks(t, m.checkFreedFolder(t, "amber", "1 offloaded file has no proven copy (a.txt)"), "verify failed")
			wantContains(t, runCLI(t, m.args("tombstone", "w", "a.txt")...), "1 offloaded file of w has a tombstone now:", "a.txt")
			m.checkFreedFolder(t, "green", "1 offloaded file is gone forever, which you accepted")
		})
	}
}

// leaveOutOtherLayout removes the layout line of "other" from the config, which
// reads it as a mirror, and returns what puts the line back.
func (m lostMachine) leaveOutOtherLayout(t *testing.T) (putBack func()) {
	t.Helper()
	body := string(readTestFile(t, m.cfgPath))
	head, other, _ := strings.Cut(body, "[destinations.other]")
	writeTestFile(t, m.cfgPath, head+"[destinations.other]"+strings.Replace(other, "layout = \"packed\"\n", "", 1))
	return func() { writeTestFile(t, m.cfgPath, body) }
}

// TestAWrongLayoutLineEndsNeitherTheAmberNorTheAlarm: read as a mirror, a
// packed destination has nothing recorded that verify would check, so the pass
// says nothing about what is there.
func TestAWrongLayoutLineEndsNeitherTheAmberNorTheAlarm(t *testing.T) {
	m := newMachineWithFreedFolder(t, "packed", "a.txt", "sub/b.txt")
	m.loseIndex(t)
	runCLI(t, m.wholeRestoreArgs()...)
	runCLI(t, m.args("verify", "backup")...)

	putBack := m.leaveOutOtherLayout(t)
	wantContains(t, runCLI(t, m.args("verify", "other")...), "nothing recorded to verify")
	m.checkNotChecked(t, "other")
	putBack()
	m.checkNotChecked(t, "other")

	loseCopyOfA(t, filepath.Join(m.root, "other"))
	_, _ = runCLIExpectErr(t, m.args("verify", "other")...)
	putBack = m.leaveOutOtherLayout(t)
	wantContains(t, runCLI(t, m.args("verify", "other")...), "nothing recorded to verify")
	m.checkFreedFolder(t, "red", "alarm")
	putBack()
	m.checkFreedFolder(t, "red", "alarm")
}

// TestStatusAfterWholeRestoreAsksNoVerifyOfAnEmptyDestination: a push of an empty
// folder records no copy, so there is nothing a verify could check.
func TestStatusAfterWholeRestoreAsksNoVerifyOfAnEmptyDestination(t *testing.T) {
	for _, layout := range []string{"packed", "mirror"} {
		t.Run(layout, func(t *testing.T) {
			m := newMachineWithFreedFolder(t, layout)
			m.loseIndex(t)
			runCLI(t, m.wholeRestoreArgs()...)

			m.checkNotChecked(t, "backup")
			m.checkFreedFolder(t, "green")
		})
	}
}
