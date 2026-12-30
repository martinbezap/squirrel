package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
)

// offloadFixture is a volume with an encrypted destination and a clear one, and offload_requires as given.
type offloadFixture struct {
	keyFixture
	requires string
	// vault is the [destinations.vault] table, without its format.
	vault string
	files []string
}

// vaultOn is the settings of a vault kept under root.
type vaultOn func(t *testing.T, root string) string

func localVault(_ *testing.T, root string) string {
	return fmt.Sprintf("type = \"local\"\nroot = %q\n", root)
}

func newOffloadFixture(t *testing.T, requires string) *offloadFixture {
	t.Helper()
	return newOffloadFixtureOn(t, requires, localVault)
}

func newOffloadFixtureOn(t *testing.T, requires string, vault vaultOn) *offloadFixture {
	t.Helper()
	isolateConfig(t)
	useFakeTerminal(t)
	f := &offloadFixture{keyFixture: newKeyFixture(t), requires: requires}
	dir := filepath.Dir(f.configPath)
	f.vault = "[destinations.vault]\n" + vault(t, filepath.Join(dir, "vault"))
	f.configure(true)
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return f
}

// configure writes the config with vault encrypted or not.
func (f *offloadFixture) configure(encrypted bool) {
	f.t.Helper()
	format := config.FormatMirror
	if encrypted {
		format = config.FormatEncrypted
	}
	f.writeConfig(`"vault", "plain"`, f.requires, fmt.Sprintf("%sformat = %q\n", f.vault, format))
}

// configureWithoutVault writes a config that declares no vault.
func (f *offloadFixture) configureWithoutVault() {
	f.t.Helper()
	f.writeConfig(`"plain"`, "", "")
}

func (f *offloadFixture) writeConfig(syncTo, requires, vault string) {
	f.t.Helper()
	dir := filepath.Dir(f.configPath)
	writeTestFile(f.t, f.configPath, fmt.Sprintf("db = %q\n[volumes.docs]\npath = %q\nsync_to = [%s]\noffload_requires = [%s]\noffload_min_age = \"0s\"\n"+
		"[destinations.plain]\ntype = \"local\"\nroot = %q\nformat = \"mirror\"\n%s",
		f.dbPath, filepath.Join(dir, "docs"), syncTo, requires, filepath.Join(dir, "plain"), vault))
}

func (f *offloadFixture) push(name string) {
	f.t.Helper()
	path := filepath.Join(filepath.Dir(f.configPath), "docs", name)
	writeTestFile(f.t, path, "content of "+name)
	f.files = append(f.files, path)
	f.squirrel("index", "docs")
	f.squirrel("sync", "--init")
}

// squirrelErr runs a command and returns what it printed and failed with.
func (f *offloadFixture) squirrelErr(args ...string) (string, error) {
	f.t.Helper()
	var out bytes.Buffer
	err := f.run(strings.NewReader(""), &out, args...)
	return out.String(), err
}

func (f *offloadFixture) squirrel(args ...string) string {
	f.t.Helper()
	out, err := f.squirrelErr(args...)
	if err != nil {
		f.t.Fatalf("squirrel %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// status runs `squirrel status`, whose exit code carries its level.
func (f *offloadFixture) status() string {
	f.t.Helper()
	out, err := f.squirrelErr("status")
	var level exitCodeError
	if err != nil && !errors.As(err, &level) {
		f.t.Fatalf("squirrel status: %v\n%s", err, out)
	}
	return out
}

// wantLostKeyWarning checks that status names key as lost for one stored file
// of vault, and is not green.
func (f *offloadFixture) wantLostKeyWarning(key string) {
	f.t.Helper()
	out := f.status()
	wantContains(f.t, out, "1 file(s) or pack(s) on \"vault\" need key "+key+", which neither the key file nor the last kit check holds",
		"If no kit holds it, declare a new destination")
	if strings.Contains(out, "overall: green") {
		f.t.Fatalf("status is green:\n%s", out)
	}
}

// wantOffload offloads the whole volume and checks which of the pushed files,
// oldest first, it freed.
func (f *offloadFixture) wantOffload(freed ...bool) string {
	f.t.Helper()
	out := f.squirrel("offload", "docs", ".")
	for i, path := range f.files {
		_, err := os.Stat(path)
		if gone := errors.Is(err, os.ErrNotExist); gone != freed[i] {
			f.t.Fatalf("%s: freed = %v, want %v\n%s", filepath.Base(path), gone, freed[i], out)
		}
	}
	return out
}

func (f *offloadFixture) setKeyFile(content string, mode os.FileMode) {
	f.t.Helper()
	_ = os.Remove(f.keyPath)
	writeTestFile(f.t, f.keyPath, content)
	if err := os.Chmod(f.keyPath, mode); err != nil {
		f.t.Fatalf("chmod: %v", err)
	}
}

func (f *offloadFixture) removeKeyFile() {
	f.t.Helper()
	if err := os.Remove(f.keyPath); err != nil {
		f.t.Fatalf("remove: %v", err)
	}
}

// keyOnlyFile is the key file with the key at index alone, or without it.
func keyFileWithout(content string, index int) string {
	return strings.Replace(content, keyLines(content)[index]+"\n", "", 1)
}

// addKeyByHand puts a second key into the key file, as an editor or a stopped
// `key new` does: no kit check sees it.
func (f *offloadFixture) addKeyByHand() {
	f.t.Helper()
	grown, err := keys.AddKey([]byte(f.keyFile()), time.Now())
	if err != nil {
		f.t.Fatalf("AddKey: %v", err)
	}
	f.setKeyFile(string(grown), 0o600)
}

// checkKitOfKeyFile runs `key check` with the key file as the kit.
func (f *offloadFixture) checkKitOfKeyFile() {
	f.t.Helper()
	if out, err := f.keyCheck(f.keyFile() + typedEnd); err != nil {
		f.t.Fatalf("key check: %v\n%s", err, out)
	}
}

// loseSecondKey takes the second key out of the key file and records the loss.
func (f *offloadFixture) loseSecondKey() {
	f.t.Helper()
	f.setKeyFile(keyFileWithout(f.keyFile(), 1), 0o600)
	f.checkKitOfKeyFile()
}

// pushUnderTwoKeys pushes a file under one key and another one after a second
// key was added, both recorded by `key new`.
func pushUnderTwoKeys(f *offloadFixture) {
	f.t.Helper()
	f.newKeys(1)
	f.push("one")
	f.newKeys(1)
	f.push("two")
}

// A second key that no kit check saw sealed a file, and the key file went back
// to what it was.
func TestOffloadKeepsWhatAnUncheckedKeySealedOnceThatKeyIsGone(t *testing.T) {
	for name, vault := range map[string]vaultOn{"local": localVault, "sftp": sftpVault} {
		t.Run(name, func(t *testing.T) {
			f := newOffloadFixtureOn(t, `"vault"`, vault)
			f.newKeys(1)
			f.push("one")
			checked := f.keyFile()
			f.addKeyByHand()
			second := f.fingerprints()[1]
			f.push("two")
			f.squirrel("verify", "vault")
			f.setKeyFile(checked, 0o600)

			f.wantLostKeyWarning(second)
			out := f.wantOffload(true, false)
			wantContains(t, out, "needs key "+second+", which neither the key file nor the last kit check holds",
				"next: copy what is missing into "+f.keyPath, "`squirrel key check`")
		})
	}
}

// The loss of a key is recorded while the destination that needs it is out of
// the config.
func TestOffloadKeepsWhatALostKeySealedWhenItsDestinationComesBack(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	pushUnderTwoKeys(f)
	second := f.fingerprints()[1]
	f.configureWithoutVault()
	f.loseSecondKey()
	f.configure(true)

	f.wantLostKeyWarning(second)
	f.wantOffload(true, false)
}

// A verify pass stamps records after the loss of their key was recorded.
func TestOffloadKeepsWhatALostKeySealedAfterALaterVerify(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	pushUnderTwoKeys(f)
	f.loseSecondKey()
	_, _ = f.squirrelErr("verify", "vault")

	f.wantOffload(true, false)
}

// The key file is gone, and the config stops saying that vault is encrypted.
func TestOffloadKeepsSealedFilesWhenTheConfigNoLongerSaysEncrypted(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(1)
	f.push("one")
	f.removeKeyFile()
	f.configure(false)

	wantContains(t, f.status(), "there is no key at "+f.keyPath+", and a kit check recorded")
	out := f.wantOffload(false)
	wantContains(t, out, "which the key file lacks", "there is no key at "+f.keyPath)

	if out, err := f.squirrelErr("sync"); err == nil {
		t.Fatalf("sync of a sealed root as a clear one succeeded:\n%s", out)
	}
	f.wantOffload(false)
}

// A key lost for good: verify raises the alarm, and verify and status name the
// key and both ways on.
func TestVerifyAndStatusNameALostKeyAndBothWaysOn(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	pushUnderTwoKeys(f)
	second := f.fingerprints()[1]
	f.loseSecondKey()
	f.wantLostKeyWarning(second)

	out, err := f.squirrelErr("verify", "vault")
	if err == nil {
		t.Fatalf("verify passed:\n%s", out)
	}
	wantContains(t, out, "1 file(s) or pack(s) on \"vault\" need key "+second+", which the key file lacks",
		"run `squirrel verify vault` again", "if no kit holds it, declare a new destination", "lacking_key=1", "ALARM vault")
	wantContains(t, f.status(), "alarm", "overall: red", "offloadable now: 14 B (1 files)")
}

// A lost key that keeps the root from opening is a finding of verify all the
// same, with its alarm, until a pass with the key clears it.
func TestVerifyNamesALostKeyWhenTheRootDoesNotOpen(t *testing.T) {
	oneKeyAtATime := pushUnderTwoKeys
	bothKeysFirst := func(f *offloadFixture) {
		f.newKeys(2)
		f.push("one")
	}
	for name, c := range map[string]struct {
		push func(*offloadFixture)
		// lost are the keys that lose takes away, by their place in the file.
		lose  func(*offloadFixture)
		lost  []int
		files int
	}{
		"the first key": {push: oneKeyAtATime, lost: []int{0}, files: 2, lose: func(f *offloadFixture) {
			f.setKeyFile(keyFileWithout(f.keyFile(), 0), 0o600)
			f.checkKitOfKeyFile()
		}},
		"every key":                 {push: oneKeyAtATime, lost: []int{0, 1}, files: 2, lose: (*offloadFixture).removeKeyFile},
		"the key of the first push": {push: bothKeysFirst, lost: []int{1}, files: 1, lose: (*offloadFixture).loseSecondKey},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOffloadFixture(t, `"vault"`)
			c.push(f)
			kit, prints := f.keyFile(), f.fingerprints()
			c.lose(f)

			out, err := f.squirrelErr("verify", "vault")
			if err == nil {
				t.Fatalf("verify passed:\n%s", out)
			}
			wantContains(t, out, fmt.Sprintf("%d file(s) or pack(s) on \"vault\" need key", c.files), "ALARM vault")
			for _, i := range c.lost {
				wantContains(t, out, prints[i])
			}
			wantContains(t, f.status(), "overall: red")

			f.setKeyFile(kit, 0o600)
			wantContains(t, f.squirrel("verify", "vault"), "lacking_key=0", "standing alarm cleared")
		})
	}
}

// A lost key costs the files that need it, and the others are freed.
func TestOffloadCountsALostKeyAgainAfterKeyCheckAlone(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	pushUnderTwoKeys(f)
	both := f.keyFile()
	f.loseSecondKey()
	f.wantOffload(true, false)

	f.setKeyFile(both, 0o600)
	f.wantOffload(true, false)
	f.checkKitOfKeyFile()
	f.wantOffload(true, true)
}

// The first key names the files, so each of them needs it.
func TestOffloadFreesNothingOnceTheFirstKeyIsLost(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	pushUnderTwoKeys(f)
	f.setKeyFile(keyFileWithout(f.keyFile(), 0), 0o600)
	f.checkKitOfKeyFile()

	f.wantOffload(false, false)
}

func TestOffloadNeedsTheKeysOfAFileInTheKeyFileAndTheCheck(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(2)
	f.push("one")
	f.push("two")
	kit := f.keyFile()

	for name, content := range map[string]string{
		"the last key removed":      keyFileWithout(kit, 1),
		"a file that doesn't parse": kit + "not a key\n",
		"a blank file":              "# nothing\n",
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			f.setKeyFile(content, 0o600)
			f.wantOffload(false, false)
		})
	}
	f.t = t
	f.removeKeyFile()
	f.wantOffload(false, false)
	f.setKeyFile(kit, 0o000)
	if _, err := os.ReadFile(f.keyPath); err != nil {
		f.wantOffload(false, false)
	}

	f.setKeyFile(kit, 0o600)
	f.addKeyByHand()
	f.wantOffload(true, true)
}

func TestOffloadRefusesAKeyNoCheckHasRecorded(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.setKeyFile(newKeyPool(t).file("A"), 0o600)
	f.push("one")
	wantContains(t, f.wantOffload(false), "which the last kit check lacks", "next: run `squirrel key check`")

	f.checkKitOfKeyFile()
	f.wantOffload(true)
}

func TestOffloadJudgesAClearDestinationAsBefore(t *testing.T) {
	f := newOffloadFixture(t, `"vault", "plain"`)
	f.newKeys(1)
	f.push("one")
	kit := f.keyFile()
	f.removeKeyFile()
	wantContains(t, f.wantOffload(false), "vault  satisfied for 0 of 1", "plain  satisfied for 1 of 1")

	f.setKeyFile(kit, 0o600)
	f.wantOffload(true)
}

func TestOffloadFreesFromAClearDestinationWithoutAKeyFile(t *testing.T) {
	f := newOffloadFixture(t, `"plain"`)
	f.newKeys(1)
	f.push("one")
	f.removeKeyFile()

	f.wantOffload(true)
}

// Records of a destination from before the config declared it encrypted name no
// key, and free nothing.
func TestOffloadKeepsWhatWasStoredBeforeTheDestinationWasEncrypted(t *testing.T) {
	f := newOffloadFixture(t, `"vault"`)
	f.newKeys(1)
	f.configure(false)
	f.push("one")
	f.configure(true)

	wantContains(t, f.wantOffload(false), "not content-verified: nothing proves vault holds this file's bytes")
}
