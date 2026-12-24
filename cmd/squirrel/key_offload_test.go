package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/status"
)

// offloadFixture is a volume of two files with an encrypted packed destination
// and a clear one, and offload_requires as given.
type offloadFixture struct {
	keyFixture
	files []string
}

func newOffloadFixture(t *testing.T, requires string) offloadFixture {
	t.Helper()
	useFakeTerminal(t)
	f := offloadFixture{keyFixture: newKeyFixture(t)}
	dir := filepath.Dir(f.configPath)
	config := fmt.Sprintf("db = %q\n[volumes.docs]\npath = %q\nsync_to = [\"vault\", \"plain\"]\noffload_requires = [%s]\n",
		f.dbPath, filepath.Join(dir, "docs"), requires)
	for _, name := range []string{"vault", "plain"} {
		config += fmt.Sprintf("[destinations.%s]\ntype = \"local\"\nroot = %q\nlayout = \"packed\"\nencrypted = %v\n",
			name, filepath.Join(dir, name), name == "vault")
	}
	writeTestFile(t, f.configPath, config)
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return f
}

func (f *offloadFixture) push(name string) {
	f.t.Helper()
	path := filepath.Join(filepath.Dir(f.configPath), "docs", name)
	writeTestFile(f.t, path, "content of "+name)
	f.files = append(f.files, path)
	f.squirrel("index", "docs")
	f.squirrel("sync", "--init")
}

func (f offloadFixture) squirrel(args ...string) string {
	f.t.Helper()
	var out bytes.Buffer
	if err := f.run(strings.NewReader(""), &out, args...); err != nil {
		f.t.Fatalf("squirrel %s: %v\n%s", strings.Join(args, " "), err, out.String())
	}
	return out.String()
}

// wantNothingFreed offloads the whole volume and checks that every file stays.
func (f offloadFixture) wantNothingFreed(wants ...string) {
	f.t.Helper()
	out := f.squirrel("offload", "docs", ".")
	wantContains(f.t, out, wants...)
	for _, path := range f.files {
		if _, err := os.Stat(path); err != nil {
			f.t.Fatalf("offload freed %s:\n%s", path, out)
		}
	}
}

func (f offloadFixture) wantKitRefusal() {
	f.t.Helper()
	check, _ := f.recorded()
	why := status.KitRefusal(f.keyPath, check)
	if !strings.Contains(why, "squirrel key check") {
		f.t.Fatalf("refusal = %q", why)
	}
	f.wantNothingFreed("encrypted, and no kit check covers the key file as it is now", "next: "+why)
}

func (f offloadFixture) wantFreed() {
	f.t.Helper()
	out := f.squirrel("offload", "docs", ".")
	for _, path := range f.files {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			f.t.Fatalf("offload kept %s: %v\n%s", path, err, out)
		}
	}
}

func (f offloadFixture) setKeyFile(content string, mode os.FileMode) {
	f.t.Helper()
	_ = os.Remove(f.keyPath)
	writeTestFile(f.t, f.keyPath, content)
	if err := os.Chmod(f.keyPath, mode); err != nil {
		f.t.Fatalf("chmod: %v", err)
	}
}

func (f offloadFixture) removeKeyFile() {
	f.t.Helper()
	if err := os.Remove(f.keyPath); err != nil {
		f.t.Fatalf("remove: %v", err)
	}
}

func TestOffloadNeedsAKitCheckThatCoversTheKeyFile(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(2)
	f.push("one")
	f.push("two")
	kit := f.keyFile()
	extra := newKeyPool(t)['X']

	for name, content := range map[string]string{
		"a key line removed":        strings.Replace(kit, keyLines(kit)[1], "", 1),
		"a key no check has seen":   kit + extra + "\n",
		"a file that doesn't parse": kit + "not a key\n",
		"a blank file":              "# nothing\n",
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			f.setKeyFile(content, 0o600)
			f.wantKitRefusal()
		})
	}
	f.t = t
	f.removeKeyFile()
	f.wantKitRefusal()
	f.setKeyFile(kit, 0o000)
	if _, err := os.ReadFile(f.keyPath); err != nil {
		f.wantKitRefusal()
	}

	f.setKeyFile(kit, 0o600)
	f.wantFreed()
}

// A record that every key is lost lists no key, and a missing or blank key file
// holds none: that is no match.
func TestOffloadRefusesWithoutAKeyFileAfterEveryKeyWasRecordedLost(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(1)
	f.push("one")
	f.removeKeyFile()
	out, err := f.keyCheck(typedEnd)
	if err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	f.wantRecorded()

	f.wantKitRefusal()
	f.setKeyFile("", 0o600)
	f.wantKitRefusal()
}

func TestOffloadRefusesAKeyNoCheckHasRecorded(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.setKeyFile(newKeyPool(t).file("A"), 0o600)
	f.push("one")
	f.wantKitRefusal()

	if out, err := f.keyCheck(f.keyFile() + typedEnd); err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	f.wantFreed()
}

// A lost key takes the proof of the encrypted destinations with it, and a
// verify pass gives it back to the files a key still opens.
func TestARecordedLossHoldsOffloadUntilVerify(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(1)
	f.push("one")
	f.newKeys(1)
	f.push("two")
	lines := keyLines(f.keyFile())
	f.setKeyFile(lines[0]+"\n", 0o600)

	out, err := f.keyCheck(f.keyFile() + typedEnd)
	if err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	wantContains(t, out, "Neither holds key ")
	f.wantNothingFreed("2 files blocked by the durability gate")

	var verify bytes.Buffer
	err = f.run(strings.NewReader(""), &verify, "verify", "vault")
	if err == nil || !strings.Contains(verify.String(), "no key in ") {
		t.Fatalf("verify: %v\n%s", err, verify.String())
	}
	out = f.squirrel("offload", "docs", ".")
	if _, err := os.Stat(f.files[0]); !os.IsNotExist(err) {
		t.Fatalf("offload kept the file of the key that stays: %v\n%s", err, out)
	}
	if _, err := os.Stat(f.files[1]); err != nil {
		t.Fatalf("offload freed the file of the lost key:\n%s", out)
	}
}

func TestOffloadJudgesAClearDestinationAsBefore(t *testing.T) {
	f := newOffloadFixture(t, `"vault", "plain"`)
	f.newKeys(1)
	f.push("one")
	kit := f.keyFile()
	f.removeKeyFile()
	f.wantNothingFreed("vault  satisfied for 0 of 1", "plain  satisfied for 1 of 1")

	f.setKeyFile(kit, 0o600)
	f.wantFreed()
}
