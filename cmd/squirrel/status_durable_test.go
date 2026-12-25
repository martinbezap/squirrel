package main

import (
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

func TestCLIDurableNoOnceVerifyWithdrewAProof(t *testing.T) {
	f := plainOnly(t)
	f.push("one")
	wantDurable(t, f.status(), "plain", "yes")
	f.removeStored("plain")
	if out, err := f.squirrelErr("verify", "plain"); err == nil {
		t.Fatalf("verify passed:\n%s", out)
	}
	f.squirrel("verify", "ack", "plain")

	f.wantRefused("plain", "not content-verified")
}

func TestCLIDurableNoOnAServerThatRunsNoHashCommand(t *testing.T) {
	f := newOffloadFixtureOn(t, `"vault"`, sftpVaultWithoutHashCommand)
	f.configure(false)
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

func TestCLIDurableNothingOnceEveryFileIsOffloaded(t *testing.T) {
	f := plainOnly(t)
	f.push("one")
	f.wantOffload(true)

	wantDurable(t, f.status(), "plain", "n/a")
}

// The loss of a copy of a file that was freed, once acknowledged, leaves the
// record of a mirror as presence and size for good. offload still frees the
// other files, and status is green.
func TestCLIDurableYesAfterAnAcknowledgedLossOnAMirror(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t, "a.txt")
	m.loseCopy(t)
	m.run(t, "verify", "ack", "usb")
	m.run(t, "verify", "usb")

	out := m.run(t, "status")

	wantDurable(t, out, "usb", "yes")
	statusLineWith(t, out, "usb", "presence+size")
	wantContains(t, out, "overall: green")
	wantContains(t, m.run(t, "offload", "pics", ".", "--dry-run"), "offloaded=1 not_durable=0")
}

// On a packed destination the failed verify pass stands until a pass succeeds,
// so status turns green with the repair. DURABLE reads yes from the
// acknowledgement on, as offload frees the file whose pack is there.
func TestCLIDurableYesAfterAnAcknowledgedLossOnAPackedDestination(t *testing.T) {
	f := plainOnly(t)
	f.push("one")
	f.squirrel("offload", "docs", ".")
	f.removeStored("plain")
	f.push("two")
	if out, err := f.squirrelErr("verify", "plain"); err == nil {
		t.Fatalf("verify passed:\n%s", out)
	}
	f.squirrel("verify", "ack", "plain")

	out := f.status()
	wantDurable(t, out, "plain", "yes")
	statusLineWith(t, out, "plain", "presence+size")
	wantContains(t, f.squirrel("offload", "docs", ".", "--dry-run"), "offloaded=1 not_durable=0")

	f.squirrel("destination", "reset", "plain", "--yes", "--forget-offloaded")
	f.squirrel("sync")
	f.squirrel("verify", "plain")

	out = f.status()
	wantDurable(t, out, "plain", "yes")
	wantContains(t, out, "overall: green")
}
