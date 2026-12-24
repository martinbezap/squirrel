package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// resetKeyCase is a state of the keys under which the only other copy of an
// offloaded file is on the encrypted destination "vault".
type resetKeyCase struct {
	// seal makes the keys and pushes the file.
	seal func(f *offloadFixture)
	// lose changes the state once the file is offloaded, and returns how to
	// change it back.
	lose func(f *offloadFixture) (restore func())
	// line is what the refusal says of vault's record, or "" for no line.
	line    string
	refused bool
}

func sealWithCheckedKey(f *offloadFixture) {
	f.newKeys(1)
	f.push("one")
}

func removeKeys(f *offloadFixture) func() {
	kit := f.keyFile()
	f.removeKeyFile()
	return func() { f.setKeyFile(kit, 0o600) }
}

var resetKeyCases = map[string]resetKeyCase{
	"a key the file holds and the check lists": {seal: sealWithCheckedKey},
	"a key no check has seen": {
		seal: func(f *offloadFixture) {
			f.setKeyFile(newKeyPool(f.t).file("A"), 0o600)
			f.push("one")
		},
		lose: func(f *offloadFixture) func() {
			return f.checkKitOfKeyFile
		},
		line:    "which the last kit check lacks; run `squirrel key check`",
		refused: true,
	},
	"a key the check lists and the file lacks": {
		seal: func(f *offloadFixture) {
			f.newKeys(2)
			f.push("one")
		},
		lose: func(f *offloadFixture) func() {
			kit := f.keyFile()
			f.setKeyFile(keyFileWithout(kit, 1), 0o600)
			return func() { f.setKeyFile(kit, 0o600) }
		},
		line:    "which the key file lacks; copy what is missing into ",
		refused: true,
	},
	"no key file": {
		seal:    sealWithCheckedKey,
		lose:    removeKeys,
		line:    "which the key file lacks; there is no key at ",
		refused: true,
	},
	"a clear record on a destination called encrypted": {
		seal: func(f *offloadFixture) {
			f.configure(false)
			f.push("one")
			f.configure(true)
		},
		refused: true,
	},
	"sealed, and no longer called encrypted": {
		seal: sealWithCheckedKey,
		lose: func(f *offloadFixture) func() {
			restore := removeKeys(f)
			f.configure(false)
			return restore
		},
		line:    "which the key file lacks; there is no key at ",
		refused: true,
	},
}

// TestCLIDestinationResetCountsAnEncryptedCopy: an encrypted destination holds
// a file while offload would accept its record.
func TestCLIDestinationResetCountsAnEncryptedCopy(t *testing.T) {
	const vaultLine = `"vault" doesn't count for 1 of them: the stored copy needs key `
	for name, c := range resetKeyCases {
		t.Run(name, func(t *testing.T) {
			f := newOffloadFixture(t, `"plain"`)
			c.seal(f)
			f.wantOffload(true)
			var restore func()
			if c.lose != nil {
				restore = c.lose(f)
			}

			dry := f.squirrel("destination", "reset", "plain", "--dry-run")
			out, err := f.squirrelErr("destination", "reset", "plain", "--yes")
			if !c.refused {
				if err != nil || strings.Contains(dry, "would refuse") {
					t.Fatalf("vault's record doesn't count: %v\n%s\n%s", err, dry, out)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "nothing else is proven to hold") {
				t.Fatalf("want the offloaded-files refusal, got %v\n%s", err, out)
			}
			for _, got := range []string{dry, out} {
				if c.line == "" {
					if strings.Contains(got, `"vault" doesn't count`) {
						t.Fatalf("no key is why vault's record doesn't count:\n%s", got)
					}
					continue
				}
				wantContains(t, got, vaultLine, c.line)
			}
			if restore != nil {
				restore()
				f.squirrel("destination", "reset", "plain", "--yes")
			}
		})
	}
}

// TestCLIDestinationResetCountsTheFilesAKeyHoldsBack: one line covers the files
// of a destination and reason, and leaves out a file something else holds.
func TestCLIDestinationResetCountsTheFilesAKeyHoldsBack(t *testing.T) {
	f := newOffloadFixture(t, `"plain"`)
	f.newKeys(1)
	f.push("one")
	f.push("two")
	f.wantOffload(true, true)
	f.removeKeyFile()

	out := f.squirrel("destination", "reset", "plain", "--dry-run")
	if strings.Count(out, `"vault" doesn't count`) != 1 || !strings.Contains(out, `"vault" doesn't count for 2 of them`) {
		t.Fatalf("want one line for both files:\n%s", out)
	}

	writeTestFile(t, filepath.Join(filepath.Dir(f.configPath), "docs", "copy"), "content of one")
	f.squirrel("index", "docs")
	wantContains(t, f.squirrel("destination", "reset", "plain", "--dry-run"), `"vault" doesn't count for 1 of them`)
}
