package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// durableCell is the DURABLE cell of target's row in the output of status.
func durableCell(t *testing.T, out, target string) string {
	t.Helper()
	column := -1
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, "DURABLE"); i >= 0 {
			column = i
			continue
		}
		fields := strings.Fields(line)
		if column >= 0 && len(line) > column && len(fields) > 0 && fields[0] == target {
			return strings.Fields(line[column:])[0]
		}
	}
	t.Fatalf("no row for %q:\n%s", target, out)
	return ""
}

func wantDurable(t *testing.T, out, target, want string) {
	t.Helper()
	if got := durableCell(t, out, target); got != want {
		t.Fatalf("DURABLE of %s = %q, want %q:\n%s", target, got, want, out)
	}
}

// wantRefused checks that the folder reads amber, DURABLE reads no on target,
// and a dry run of offload refuses there for reason.
func (f *offloadFixture) wantRefused(target, reason string) {
	f.t.Helper()
	out := f.status()
	wantDurable(f.t, out, target, "no")
	statusLineWith(f.t, out, "docs  ", "[amber]")
	wantContains(f.t, f.squirrel("offload", "docs", ".", "--dry-run"), target+": ", reason)
}

// plainOnly is a fixture whose one destination is the clear plain, which is
// required.
func plainOnly(t *testing.T) *offloadFixture {
	t.Helper()
	f := newOffloadFixture(t, `"plain"`)
	f.writeConfig(`"plain"`, `"plain"`, "")
	return f
}

// removeStored removes the objects and packs the destination holds, and leaves
// its placement maps.
func (f *offloadFixture) removeStored(destination string) {
	f.t.Helper()
	root := filepath.Join(filepath.Dir(f.configPath), destination)
	var removed int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		dir := filepath.Base(filepath.Dir(path))
		if (dir != "packs" && dir != "objects") || strings.HasPrefix(d.Name(), "map-") {
			return nil
		}
		removed++
		return os.Remove(path)
	})
	if err != nil || removed == 0 {
		f.t.Fatalf("removed %d stored files of %s: %v", removed, destination, err)
	}
}

func TestCLIDurableNoOnceAKeyAFileNeedsIsGone(t *testing.T) {
	for name, lose := range map[string]func(*offloadFixture){
		"the key file is gone": (*offloadFixture).removeKeyFile,
		"a key is missing in it": func(f *offloadFixture) {
			f.setKeyFile(keyFileWithout(f.keyFile(), 1), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOffloadFixture(t, `"vault"`)
			pushUnderTwoKeys(f)
			wantDurable(t, f.status(), "vault", "yes")

			lose(f)

			f.wantRefused("vault", "needs key")
		})
	}
}

// addVolume syncs a second folder of one file to usb, which it requires too.
func (m mirrorCLI) addVolume(t *testing.T, name string) {
	t.Helper()
	root := filepath.Dir(m.config)
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeTestFile(t, filepath.Join(dir, name+".txt"), "content of "+name)
	config, err := os.ReadFile(m.config)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, m.config, fmt.Sprintf("%s[volumes.%s]\npath = %q\nsync_to = [\"usb\"]\noffload_requires = [\"usb\"]\noffload_min_age = \"0s\"\n", config, name, dir))
	m.run(t, "index", name)
	m.run(t, "sync", name, "--init")
}

// A refused sync of one folder takes the proof of every folder on the mirror.
// The other folder has no failed run of its own, and reads no and amber.
func TestCLIDurableNoOnceAProofIsWithdrawn(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello"})
	m.addVolume(t, "docs")
	wantDurable(t, m.run(t, "status", "docs"), "usb", "yes")

	receipts, err := filepath.Glob(filepath.Join(m.mirror, "pics", ".squirrel-index", "run-*"))
	if err != nil || len(receipts) == 0 {
		t.Fatalf("receipts of pics: %v, %v", receipts, err)
	}
	for _, receipt := range receipts {
		if err := os.Remove(receipt); err != nil {
			t.Fatal(err)
		}
	}
	refusal, _ := runCLIExpectErr(t, "--config", m.config, "sync", "pics")
	wantContains(t, refusal, "status=refused")

	out, err := runCLIExpectErr(t, "--config", m.config, "status", "docs")
	var level exitCodeError
	if !errors.As(err, &level) || level.code != 1 {
		t.Fatalf("status: %v, want exit 1:\n%s", err, out)
	}
	wantDurable(t, out, "usb", "no")
	wantContains(t, out, "[amber]", "offloadable now: 0 B (0 files)")
	wantContains(t, m.run(t, "offload", "docs", ".", "--dry-run"), "usb: ", "not content-verified")
}

func TestCLIDurableNoOnAServerThatRunsNoHashCommand(t *testing.T) {
	f := newOffloadFixtureOn(t, `"vault"`, sftpVaultWithoutHashCommand)
	f.newKeys(1)
	f.push("one")

	f.wantRefused("vault", "not content-verified")
}

func TestCLIDurableNoOnceAPlainDestinationIsDeclaredEncrypted(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(1)
	f.configure(false)
	f.push("one")
	wantDurable(t, f.status(), "vault", "yes")

	f.configure(true)

	f.wantRefused("vault", "not content-verified")
}

// Until the next sync a file new to the folder reads no, also one whose
// content went to the destination before.
func TestCLIDurableNoForAFileThatIsNotSyncedYet(t *testing.T) {
	for name, c := range map[string]struct{ content, reason string }{
		"a new content":           {"something else", "evidence is behind"},
		"a content synced before": {"content of one", "not pushed since this file appeared"},
	} {
		t.Run(name, func(t *testing.T) {
			f := plainOnly(t)
			f.push("one")
			writeTestFile(t, filepath.Join(filepath.Dir(f.configPath), "docs", "later"), c.content)
			f.squirrel("index", "docs")

			f.wantRefused("plain", c.reason)

			f.squirrel("sync")
			wantDurable(t, f.status(), "plain", "yes")
		})
	}
}

// A file that was gone at the only push, and came back, is covered by the runs
// both targets hold and has reached neither.
func TestCLIDurableNoForAFileThatCameBackSinceThePush(t *testing.T) {
	f := plainOnly(t)
	dir := filepath.Dir(f.configPath)
	usb, late := filepath.Join(dir, "usb"), filepath.Join(dir, "docs", "late")
	if err := os.Mkdir(usb, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f.writeConfig(`"plain", "usb"`, `"plain", "usb"`,
		fmt.Sprintf("[destinations.usb]\ntype = \"local\"\nroot = %q\nformat = \"mirror\"\n", usb))
	writeTestFile(t, late, "content of late")
	f.squirrel("index", "docs")
	if err := os.Remove(late); err != nil {
		t.Fatal(err)
	}
	f.squirrel("index", "docs")
	f.push("one")

	writeTestFile(t, late, "content of late")
	f.squirrel("index", "docs")

	f.wantRefused("plain", "not pushed since this file appeared")
	f.wantRefused("usb", "not pushed since this file appeared")

	f.squirrel("sync")
	out := f.status()
	wantDurable(t, out, "plain", "yes")
	wantDurable(t, out, "usb", "yes")
}

func TestCLIDurableNothingOnceEveryFileIsOffloaded(t *testing.T) {
	f := plainOnly(t)
	f.push("one")
	f.wantOffload(true)

	wantDurable(t, f.status(), "plain", "n/a")
}

// The loss of a copy of a file that was freed, once acknowledged, leaves the
// record of a mirror as presence and size for good. offload still frees the
// other files, DURABLE reads yes for them, and status is green once the lost one
// has a tombstone.
func TestCLIDurableYesAfterAnAcknowledgedLossOnAMirror(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)
	m.run(t, "verify", "clear-alarm", "usb")
	m.run(t, "verify", "usb")
	m.run(t, "tombstone", "pics", ".")

	out := m.run(t, "status")

	wantDurable(t, out, "usb", "yes")
	statusLineWith(t, out, "usb", "presence+size")
	wantGoneFile(t, out)
	wantContains(t, m.run(t, "offload", "pics", ".", "--dry-run"), "offloaded=1 not_durable=0")
}

// On an encrypted destination the failed verify pass stands until a pass succeeds,
// so the alarm ends with the repair. The tombstone of the lost file counts on
// once a reset has dropped the record of the loss. DURABLE reads yes from the
// acknowledgement on, as offload frees the file whose pack is there.
func TestCLIDurableYesAfterAnAcknowledgedLossOnAnEncryptedDestination(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.writeConfig(`"vault"`, `"vault"`, f.vault+"format = \"encrypted\"\n")
	f.newKeys(1)
	f.push("one")
	f.squirrel("offload", "docs", ".")
	f.removeStored("vault")
	f.push("two")
	if out, err := f.squirrelErr("verify", "vault"); err == nil {
		t.Fatalf("verify passed:\n%s", out)
	}
	f.squirrel("verify", "clear-alarm", "vault")
	f.squirrel("tombstone", "docs", ".")

	out := f.status()
	wantDurable(t, out, "vault", "yes")
	statusLineWith(t, out, "vault", "presence+size")
	wantContains(t, out, "1 offloaded file is gone forever, which you accepted")
	wantContains(t, f.squirrel("offload", "docs", ".", "--dry-run"), "offloaded=1 not_durable=0")

	f.squirrel("destination", "reset", "vault", "--yes", "--forget-offloaded")
	f.squirrel("sync")
	f.squirrel("verify", "vault")

	out = f.status()
	wantDurable(t, out, "vault", "yes")
	wantContains(t, out, "1 offloaded file is gone forever, which you accepted")
}
