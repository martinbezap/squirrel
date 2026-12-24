package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

const (
	typedEnd    = "\x04"
	typedCancel = "\x03"
)

// keyFixture is a config with its own index, and the key file beside it.
type keyFixture struct {
	t                           *testing.T
	configPath, keyPath, dbPath string
}

func newKeyFixture(t *testing.T) keyFixture {
	t.Helper()
	dir := t.TempDir()
	f := keyFixture{
		t:          t,
		configPath: filepath.Join(dir, "config.toml"),
		keyPath:    filepath.Join(dir, "key.txt"),
		dbPath:     filepath.Join(dir, "index.db"),
	}
	writeTestFile(t, f.configPath, "db = \""+f.dbPath+"\"\n")
	return f
}

// useFakeTerminal makes every stream of the key commands read as a terminal.
func useFakeTerminal(t *testing.T) {
	t.Helper()
	isTerm, raw := isTerminal, makeRaw
	t.Cleanup(func() { isTerminal, makeRaw = isTerm, raw })
	isTerminal = func(any) bool { return true }
	makeRaw = func(any) (func(), error) { return func() {}, nil }
}

// typist types one answer per prompt, each made from the output shown so far.
// After the last answer the input ends, once: a prompt that reads on would loop
// and fill the memory, so that stops the test run.
type typist struct {
	shown   *bytes.Buffer
	answers []func(shown string) string
	pending []byte
	ended   bool
}

func (p *typist) Read(b []byte) (int, error) {
	if len(p.pending) == 0 {
		if len(p.answers) == 0 {
			if p.ended {
				panic("typist: read again after the input ended")
			}
			p.ended = true
			return 0, io.EOF
		}
		p.pending = []byte(p.answers[0](p.shown.String()))
		p.answers = p.answers[1:]
	}
	n := copy(b, p.pending)
	p.pending = p.pending[n:]
	return n, nil
}

func types(text string) func(string) string { return func(string) string { return text } }

// shownKit cuts the kit out of what `key new` printed, as a user copies it.
func shownKit(shown string) string {
	start := strings.Index(shown, "\r\n\r\n") + len("\r\n\r\n")
	end := strings.LastIndex(shown, "AGE-SECRET-KEY-PQ-1")
	end += strings.Index(shown[end:], "\n") + 1
	return shown[start:end]
}

func pastesShownKit(shown string) string { return shownKit(shown) + typedEnd }

func (f keyFixture) run(in io.Reader, out *bytes.Buffer, args ...string) error {
	f.t.Helper()
	root := newRootCmd()
	root.SetIn(in)
	root.SetOut(out)
	root.SetErr(out)
	root.SetArgs(append([]string{"--config", f.configPath}, args...))
	return root.Execute()
}

// keyNew runs `key new`, typing the answers in order.
func (f keyFixture) keyNew(answers ...func(string) string) (string, error) {
	var out bytes.Buffer
	err := f.run(&typist{shown: &out, answers: answers}, &out, "key", "new")
	return out.String(), err
}

// keyCheck runs `key check` with input as standard input.
func (f keyFixture) keyCheck(input string) (string, error) {
	var out bytes.Buffer
	err := f.run(strings.NewReader(input), &out, "key", "check")
	return out.String(), err
}

func (f keyFixture) keyFile() string {
	f.t.Helper()
	content, err := os.ReadFile(f.keyPath)
	if err != nil {
		f.t.Fatalf("read key file: %v", err)
	}
	return string(content)
}

func (f keyFixture) fingerprints() []string {
	f.t.Helper()
	k, err := keys.Read(f.keyPath)
	if err != nil {
		f.t.Fatalf("keys.Read: %v", err)
	}
	return k.Fingerprints()
}

// recorded is the newest kit check; checked is false when there is none.
func (f keyFixture) recorded() (check store.KitCheck, checked bool) {
	f.t.Helper()
	s, err := store.Open(f.dbPath)
	if err != nil {
		f.t.Fatalf("store.Open: %v", err)
	}
	defer s.Close()
	check, err = s.LatestKitCheck(context.Background())
	if store.IsNotFound(err) {
		return check, false
	}
	if err != nil {
		f.t.Fatalf("LatestKitCheck: %v", err)
	}
	return check, true
}

func (f keyFixture) wantRecorded(fingerprints ...string) {
	f.t.Helper()
	check, checked := f.recorded()
	if !checked || !slices.Equal(check.Fingerprints, fingerprints) {
		f.t.Fatalf("recorded = %v %v, want %v", checked, check.Fingerprints, fingerprints)
	}
}

// newKeys leaves a key file with n keys, each recorded by `key new`.
func (f keyFixture) newKeys(n int) {
	f.t.Helper()
	useFakeTerminal(f.t)
	for range n {
		if out, err := f.keyNew(pastesShownKit); err != nil {
			f.t.Fatalf("key new: %v\n%s", err, out)
		}
	}
}

// keyLines returns the secret key lines of a key file or kit.
func keyLines(content string) []string {
	var lines []string
	for line := range strings.Lines(content) {
		if strings.HasPrefix(line, "AGE-SECRET-KEY") {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

func wantContains(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func wantNoKey(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(text, "AGE-SECRET-KEY-PQ-1") {
			t.Errorf("key material in:\n%s", text)
		}
	}
}

func TestKeyNewWritesWhatWasPastedBack(t *testing.T) {
	f := newKeyFixture(t)
	useFakeTerminal(t)

	out, err := f.keyNew(pastesShownKit)
	if err != nil {
		t.Fatalf("key new: %v\n%s", err, out)
	}
	first := f.keyFile()
	if shown := strings.ReplaceAll(shownKit(out), "\r\n", "\n"); shown != first {
		t.Fatalf("shown kit differs from the key file")
	}
	info, err := os.Stat(f.keyPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v, err %v", info.Mode().Perm(), err)
	}
	wantContains(t, out, "new\r\nentry", "Keep this kit in your password manager.", "nothing encrypted can ever be opened", "Recorded as run #")
	if n := strings.Count(out, "AGE-SECRET-KEY"); n != 1 {
		t.Fatalf("the key was printed %d times", n)
	}
	f.wantRecorded(f.fingerprints()...)

	out, err = f.keyNew(pastesShownKit)
	if err != nil {
		t.Fatalf("second key new: %v\n%s", err, out)
	}
	if !strings.HasPrefix(f.keyFile(), first) || len(f.fingerprints()) != 2 {
		t.Fatalf("the second key was not added after the first")
	}
	wantContains(t, out, "Replace the", "in place of the old one")
	f.wantRecorded(f.fingerprints()...)
}

func TestKeyNewAsksAgainAfterAWrongPaste(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	old := f.keyFile()

	out, err := f.keyNew(
		types(old+typedEnd),
		types(typedEnd),
		func(shown string) string { return shownKit(shown)[:len(shownKit(shown))-20] + typedEnd },
		pastesShownKit,
	)
	if err != nil {
		t.Fatalf("key new: %v\n%s", err, out)
	}
	wantContains(t, out, "it holds other keys", "no key in it", "cut off or mistyped")
	if len(f.fingerprints()) != 2 {
		t.Fatalf("want two keys after the good paste")
	}
}

func TestKeyNewGivenUpWritesNothing(t *testing.T) {
	for name, last := range map[string]func(string) string{
		"Ctrl-C":            types(typedCancel),
		"paste then Ctrl-C": func(shown string) string { return shownKit(shown) + typedCancel },
		"terminal closed":   types(""),
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFixture(t)
			useFakeTerminal(t)
			out, err := f.keyNew(last)
			if !errors.Is(err, errKitCancelled) {
				t.Fatalf("err = %v\n%s", err, out)
			}
			wantContains(t, err.Error(), "no key was written", "delete that entry")
			wantNoKey(t, err.Error())
			if _, err := os.Stat(f.keyPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a key file exists: %v", err)
			}
			if _, checked := f.recorded(); checked {
				t.Fatalf("a kit check was recorded")
			}

			f.newKeys(1)
			before := f.keyFile()
			out, err = f.keyNew(last)
			if !errors.Is(err, errKitCancelled) {
				t.Fatalf("second key: err = %v\n%s", err, out)
			}
			wantContains(t, err.Error(), "no key was written", "into your password manager again")
			if f.keyFile() != before {
				t.Fatalf("the key file changed")
			}
		})
	}
}

// A failed write may leave the new file in place, so the advice keeps the kit.
func TestKeyNewKeepsTheKitWhenTheWriteFails(t *testing.T) {
	f := newKeyFixture(t)
	useFakeTerminal(t)
	if err := os.Symlink(filepath.Join("missing", "key.txt"), f.keyPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	out, err := f.keyNew(pastesShownKit)
	if err == nil {
		t.Fatalf("key new succeeded:\n%s", out)
	}
	wantContains(t, err.Error(), "Keep the kit you saved", "squirrel key check")
	wantNoKey(t, err.Error())
	if _, checked := f.recorded(); checked {
		t.Fatalf("a kit check was recorded")
	}
}

func TestKeyNewNeedsATerminal(t *testing.T) {
	f := newKeyFixture(t)
	out, err := f.keyNew()
	if err == nil || !strings.Contains(err.Error(), "runs only in a terminal") {
		t.Fatalf("err = %v", err)
	}
	wantNoKey(t, out)
	if _, err := os.Stat(f.keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a key file exists: %v", err)
	}
}

// The volume would copy the key to its destinations.
func TestKeyCommandsRefuseAKeyFileInAVolume(t *testing.T) {
	f := newKeyFixture(t)
	useFakeTerminal(t)
	outside := "db = \"" + f.dbPath + "\"\n"
	inVolume := outside + "[volumes.home]\npath = \"" + filepath.Dir(f.configPath) + "\"\n"
	refuses := func(command string, out string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("key %s succeeded:\n%s", command, out)
		}
		wantContains(t, err.Error(), "lies in volume \"home\"", "--config or SQUIRREL_CONFIG")
		wantNoKey(t, out, err.Error())
		if strings.Contains(out, "Paste") {
			t.Errorf("key %s asked for a paste:\n%s", command, out)
		}
	}

	writeTestFile(t, f.configPath, inVolume)
	out, err := f.keyNew(pastesShownKit)
	refuses("new", out, err)
	out, err = f.keyCheck(typedEnd)
	refuses("check", out, err)
	if _, err := os.Stat(f.keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a key file exists: %v", err)
	}
	if _, checked := f.recorded(); checked {
		t.Fatalf("a kit check was recorded")
	}

	writeTestFile(t, f.configPath, outside)
	f.newKeys(1)
	writeTestFile(t, f.configPath, inVolume)
	before := f.keyFile()
	out, err = f.keyNew(pastesShownKit)
	refuses("new", out, err)
	out, err = f.keyCheck(before + typedEnd)
	refuses("check", out, err)
	wantContains(t, err.Error(), "may already be on that volume's destinations")
	if f.keyFile() != before {
		t.Fatalf("the key file changed")
	}
}

func TestKeyNewNeedsATerminalOnBothSides(t *testing.T) {
	for name, isInput := range map[string]bool{"only the input is one": true, "only the output is one": false} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFixture(t)
			useFakeTerminal(t)
			isTerminal = func(stream any) bool {
				_, input := stream.(*typist)
				return input == isInput
			}
			out, err := f.keyNew(pastesShownKit)
			if err == nil || !strings.Contains(err.Error(), "runs only in a terminal") {
				t.Fatalf("err = %v", err)
			}
			wantNoKey(t, out)
			if _, err := os.Stat(f.keyPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a key file exists: %v", err)
			}
		})
	}
}

// Echo must be off before a kit appears or is pasted, and on again afterwards.
func TestKeyCommandsSwitchEchoOffAndOnAgain(t *testing.T) {
	for name, c := range map[string]struct {
		command string
		answer  func(f keyFixture) func(string) string
	}{
		"new":             {"new", func(keyFixture) func(string) string { return pastesShownKit }},
		"new, given up":   {"new", func(keyFixture) func(string) string { return types(typedCancel) }},
		"check":           {"check", func(f keyFixture) func(string) string { return types(f.keyFile() + typedEnd) }},
		"check, given up": {"check", func(keyFixture) func(string) string { return types(typedCancel) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFixture(t)
			f.newKeys(1)
			var out bytes.Buffer
			raw, shownBefore := false, ""
			makeRaw = func(any) (func(), error) {
				raw, shownBefore = true, out.String()
				return func() { raw = false }, nil
			}
			answer := c.answer(f)
			in := &typist{shown: &out, answers: []func(string) string{func(shown string) string {
				if !raw {
					t.Errorf("the paste is read with echo on")
				}
				return answer(shown)
			}}}

			_ = f.run(in, &out, "key", c.command)
			if len(in.answers) != 0 {
				t.Fatalf("nothing was read:\n%s", out.String())
			}
			wantNoKey(t, shownBefore)
			if strings.Contains(shownBefore, "Paste") {
				t.Errorf("asked for the paste with echo on:\n%s", shownBefore)
			}
			if raw {
				t.Errorf("the terminal is left without echo")
			}
		})
	}
}

func TestKeyNewRefusesWhileARecordedKeyIsMissing(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(2)
	full, prints := f.keyFile(), f.fingerprints()

	shortened := full[:strings.Index(full, "# key 2")]
	writeTestFile(t, f.keyPath, shortened)
	out, err := f.keyNew(pastesShownKit)
	if err == nil {
		t.Fatalf("key new succeeded:\n%s", out)
	}
	wantContains(t, err.Error(), "no new key", "lacks key "+prints[1], "copy it back")
	wantNoKey(t, out)
	if f.keyFile() != shortened {
		t.Fatalf("the key file changed")
	}

	if err := os.Remove(f.keyPath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	out, err = f.keyNew(pastesShownKit)
	if err == nil {
		t.Fatalf("key new succeeded with no key file:\n%s", out)
	}
	wantContains(t, err.Error(), prints[0], prints[1], "save your recovery kit as that file")
	f.wantRecorded(prints...)
}

func TestKeyNewRefusesADamagedKeyFile(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	damaged := strings.TrimSpace(f.keyFile())
	damaged = damaged[:len(damaged)-10]
	writeTestFile(t, f.keyPath, damaged)

	out, err := f.keyNew(pastesShownKit)
	if err == nil {
		t.Fatalf("key new succeeded:\n%s", out)
	}
	wantContains(t, err.Error(), "line 3", "cut off or mistyped", "move the file aside")
	wantNoKey(t, out, err.Error())

	out, err = f.keyCheck(damaged + typedEnd)
	if err == nil {
		t.Fatalf("key check succeeded:\n%s", out)
	}
	wantContains(t, err.Error(), "line 3", "move the file aside")
	wantNoKey(t, out, err.Error())
}

func TestKeyCommandsKeepTheReadableKeysOfABrokenKeyFile(t *testing.T) {
	for name, c := range map[string]struct {
		damage func(keyFile string)
		want   string
	}{
		"a damaged second key": {func(path string) {
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			writeTestFile(t, path, string(content[:len(content)-10]))
		}, "keep a copy of the file"},
		"no permission to read": {func(path string) {
			if err := os.Chmod(path, 0o000); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			if _, err := os.ReadFile(path); err == nil {
				t.Skip("this user reads a file without permission to")
			}
		}, "make the file readable"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFixture(t)
			f.newKeys(2)
			kit := f.keyFile()
			recorded, _ := f.recorded()
			c.damage(f.keyPath)

			newOut, newErr := f.keyNew(pastesShownKit)
			checkOut, checkErr := f.keyCheck(kit + typedEnd)
			for command, err := range map[string]error{"new": newErr, "check": checkErr} {
				if err == nil {
					t.Fatalf("key %s succeeded", command)
				}
				wantContains(t, err.Error(), c.want)
				if strings.Contains(err.Error(), "aside") {
					t.Errorf("key %s advises to move the file aside: %v", command, err)
				}
				wantNoKey(t, err.Error())
			}
			wantNoKey(t, newOut, checkOut)
			if after, _ := f.recorded(); after.AtNs != recorded.AtNs {
				t.Fatalf("a kit check was recorded")
			}
		})
	}
}

// whileWaiting does what another terminal does before the answer is typed.
func whileWaiting(do func(), answer func(shown string) string) func(string) string {
	return func(shown string) string {
		do()
		return answer(shown)
	}
}

// sharingIndex is a second config on the same index, with a copy of the key
// file.
func (f keyFixture) sharingIndex() keyFixture {
	f.t.Helper()
	other := newKeyFixture(f.t)
	other.dbPath = f.dbPath
	writeTestFile(f.t, other.configPath, "db = \""+f.dbPath+"\"\n")
	writeTestFile(f.t, other.keyPath, f.keyFile())
	if err := os.Chmod(other.keyPath, 0o600); err != nil {
		f.t.Fatalf("chmod: %v", err)
	}
	return other
}

func TestKeyCheckReadsTheKeyFileAndRecordAfterThePaste(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	old := f.keyFile()

	var out bytes.Buffer
	in := &typist{shown: &out, answers: []func(string) string{
		whileWaiting(func() { f.newKeys(1) }, types(old+typedEnd)),
	}}
	if err := f.run(in, &out, "key", "check"); err == nil {
		t.Fatalf("key check succeeded:\n%s", out.String())
	}
	wantContains(t, out.String(), "the kit lacks key "+f.fingerprints()[1])
	f.wantRecorded(f.fingerprints()...)

	// Another config on the same index records a key: the check names it.
	other, kit := f.sharingIndex(), f.keyFile()
	out.Reset()
	in = &typist{shown: &out, answers: []func(string) string{
		whileWaiting(func() { other.newKeys(1) }, types(kit+typedEnd)),
	}}
	if err := f.run(in, &out, "key", "check"); err != nil {
		t.Fatalf("key check: %v\n%s", err, out.String())
	}
	wantContains(t, out.String(), "Neither holds key "+other.fingerprints()[2])
}

func TestKeyCheckRecordsALossOnlyAfterAskingForIt(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	prints := f.fingerprints()

	var out bytes.Buffer
	in := &typist{shown: &out, answers: []func(string) string{
		whileWaiting(func() {
			if err := os.Remove(f.keyPath); err != nil {
				t.Fatalf("remove: %v", err)
			}
		}, types(typedEnd)),
	}}
	err := f.run(in, &out, "key", "check")
	if err == nil {
		t.Fatalf("key check succeeded:\n%s", out.String())
	}
	wantContains(t, err.Error(), "no key in it; nothing is recorded")
	f.wantRecorded(prints...)
}

// The other config records a key that this key file lacks, so this file must
// never be copied over the kit.
func TestKeyNewLooksAtTheRecordAgainBeforeItWrites(t *testing.T) {
	for name, answer := range map[string]func(string) string{
		"pasted back": pastesShownKit,
		"given up":    types(typedCancel),
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFixture(t)
			f.newKeys(1)
			other, before := f.sharingIndex(), f.keyFile()

			out, err := f.keyNew(whileWaiting(func() { other.newKeys(1) }, answer))
			if err == nil {
				t.Fatalf("key new succeeded:\n%s", out)
			}
			wantContains(t, err.Error(), "no key was written", "take the earlier one back")
			if strings.Contains(err.Error(), "copy the whole of") {
				t.Errorf("advises to overwrite the kit: %v", err)
			}
			wantNoKey(t, err.Error())
			if f.keyFile() != before {
				t.Fatalf("the key file changed")
			}
			f.wantRecorded(other.fingerprints()...)
		})
	}
}

func TestKeyNewWritesNothingOverAChangedKeyFile(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	recorded, _ := f.recorded()
	changed := f.keyFile() + "# a note added meanwhile\n"

	out, err := f.keyNew(whileWaiting(func() { writeTestFile(t, f.keyPath, changed) }, pastesShownKit))
	if err == nil {
		t.Fatalf("key new succeeded:\n%s", out)
	}
	wantContains(t, err.Error(), "changed while the command waited", "copy the whole of "+f.keyPath)
	if f.keyFile() != changed {
		t.Fatalf("the key file changed")
	}
	if after, _ := f.recorded(); after.AtNs != recorded.AtNs {
		t.Fatalf("a kit check was recorded")
	}
}

// A password manager can join two lines or paste one twice.
func TestKeyPasteWithAHiddenOrRepeatedKeyWritesNothing(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	before := f.keyFile()
	recorded, _ := f.recorded()
	for name, c := range map[string]struct {
		paste func(kit string) string
		want  string
	}{
		"joined into a comment": {func(kit string) string {
			lines := keyLines(kit)
			return "# key 1 " + lines[0] + "\n" + lines[1] + "\n"
		}, "a key inside a comment"},
		"a key twice": {func(kit string) string {
			return kit + keyLines(kit)[1] + "\n"
		}, "repeats the key of line"},
	} {
		t.Run(name, func(t *testing.T) {
			var pasted string
			out, err := f.keyNew(func(shown string) string {
				pasted = c.paste(strings.ReplaceAll(shownKit(shown), "\r\n", "\n"))
				return pasted + typedEnd
			}, types(typedCancel))
			if !errors.Is(err, errKitCancelled) {
				t.Fatalf("err = %v\n%s", err, out)
			}
			wantContains(t, out, c.want)
			if f.keyFile() != before {
				t.Fatalf("the key file changed")
			}

			out, err = f.keyCheck(pasted + typedEnd)
			if err == nil {
				t.Fatalf("key check succeeded:\n%s", out)
			}
			wantContains(t, err.Error(), c.want, "nothing is recorded")
			wantNoKey(t, out, err.Error())
			if after, _ := f.recorded(); after.AtNs != recorded.AtNs {
				t.Fatalf("a kit check was recorded")
			}
		})
	}
}

func TestKeyCommandsRepeatNoArgument(t *testing.T) {
	f := newKeyFixture(t)
	const secret = "AGE-SECRET-KEY-PQ-1EXAMPLE"
	for _, command := range []string{"new", "check"} {
		var out bytes.Buffer
		err := f.run(strings.NewReader(""), &out, "key", command, secret)
		if err == nil {
			t.Fatalf("key %s took an argument", command)
		}
		wantNoKey(t, out.String(), err.Error())
	}
}

func TestKeyCheckRecordsAMatchFromAPipe(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(2)
	lines := keyLines(f.keyFile())
	isTerminal = func(any) bool { return false }

	// A password manager may drop the comments, pad the lines and use
	// carriage returns.
	out, err := f.keyCheck("\r  " + lines[0] + "  \r\n\r" + lines[1])
	if err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	wantContains(t, out, "The kit matches", "Recorded as run #")
	wantNoKey(t, out)
	f.wantRecorded(f.fingerprints()...)
}

func TestKeyCheckReadsATypedKit(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	before, _ := f.recorded()

	typed := strings.ReplaceAll(f.keyFile(), "\n", "\r")
	out, err := f.keyCheck(typed + typedEnd)
	if err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	wantContains(t, out, "Paste the recovery kit", "The kit matches")
	wantNoKey(t, out)
	if after, _ := f.recorded(); after.AtNs <= before.AtNs {
		t.Fatalf("no new record")
	}
}

func TestKeyCheckNamesEveryDifference(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(2)
	full, prints := f.keyFile(), f.fingerprints()
	lines := keyLines(full)
	before, _ := f.recorded()

	for name, c := range map[string]struct {
		keyFile, kit string
		want         []string
		unwanted     string
	}{
		"kit lacks the last key": {full, lines[0], []string{
			"the kit lacks key " + prints[1], "the last key differs", "Copy the whole of"}, ""},
		"key file lacks the last key": {lines[0], full, []string{
			"the key file lacks key " + prints[1], "the last key differs", "Leave the kit as it is"}, "Copy the whole of"},
		"another order": {full, lines[1] + "\n" + lines[0], []string{
			"the first key differs", "the last key differs", "same keys in another order"}, "Copy the whole of"},
	} {
		t.Run(name, func(t *testing.T) {
			writeTestFile(t, f.keyPath, c.keyFile)
			out, err := f.keyCheck(c.kit + typedEnd)
			if err == nil {
				t.Fatalf("key check succeeded:\n%s", out)
			}
			wantContains(t, out, c.want...)
			wantNoKey(t, out, err.Error())
			if c.unwanted != "" && strings.Contains(out, c.unwanted) {
				t.Errorf("unwanted %q in:\n%s", c.unwanted, out)
			}
			if after, _ := f.recorded(); after.AtNs != before.AtNs {
				t.Fatalf("a mismatch was recorded")
			}
		})
	}
}

func TestKeyCheckWithNoKeyFileNamesWhatTheKitLacks(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(2)
	full, prints := f.keyFile(), f.fingerprints()
	other := newKeyFixture(t)
	other.newKeys(1)
	if err := os.Remove(f.keyPath); err != nil {
		t.Fatalf("remove: %v", err)
	}

	for name, c := range map[string]struct {
		kit   string
		older bool
	}{
		"an older copy":         {full[:strings.Index(full, "# key 2")], true},
		"another machine's kit": {other.keyFile(), false},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := f.keyCheck(c.kit + typedEnd)
			if err == nil {
				t.Fatalf("key check succeeded:\n%s", out)
			}
			wantContains(t, err.Error(), "the kit lacks", prints[1], "Paste a copy that holds it")
			if save := strings.Contains(err.Error(), "save"); save != c.older {
				t.Errorf("advises to save the kit = %v, want %v: %v", save, c.older, err)
			}
			wantNoKey(t, out, err.Error())
			f.wantRecorded(prints...)
		})
	}
}

// Whoever saved another machine's kit as the key file must not be told that
// their own keys are lost.
func TestKeyCommandsWithAnotherMachinesKeys(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	own, prints := f.keyFile(), f.fingerprints()
	other := newKeyFixture(t)
	other.newKeys(1)
	foreign := other.keyFile()

	out, err := f.keyCheck(foreign + typedEnd)
	if err == nil {
		t.Fatalf("key check succeeded:\n%s", out)
	}
	wantContains(t, out, "one of them belongs to another machine. Change neither.")
	if strings.Contains(out, "Copy") || strings.Contains(out, "in its place") {
		t.Errorf("advises to change something:\n%s", out)
	}

	writeTestFile(t, f.keyPath, foreign)
	out, err = f.keyCheck(own + typedEnd)
	if err == nil || !strings.Contains(out, "Change neither") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	for command, run := range map[string]func() (string, error){
		"check": func() (string, error) { return f.keyCheck(foreign + typedEnd) },
		"new":   func() (string, error) { return f.keyNew(pastesShownKit) },
	} {
		out, err := run()
		if err == nil {
			t.Fatalf("key %s succeeded:\n%s", command, out)
		}
		wantContains(t, err.Error(), "holds none of the keys", "Move it aside")
		wantNoKey(t, out, err.Error())
	}
	if f.keyFile() != foreign {
		t.Fatalf("the key file changed")
	}
	f.wantRecorded(prints...)
}

// An empty key file must not stand between a user and recording a loss.
func TestKeyCheckTreatsAnEmptyKeyFileAsNone(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	kit, prints := f.keyFile(), f.fingerprints()
	writeTestFile(t, f.keyPath, "")

	out, err := f.keyCheck(kit + typedEnd)
	if err == nil {
		t.Fatalf("key check succeeded:\n%s", out)
	}
	wantContains(t, err.Error(), "save the kit as "+f.keyPath)
	f.wantRecorded(prints...)

	out, err = f.keyCheck(typedEnd)
	if err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	wantContains(t, out, "records that every key is lost")
	f.wantRecorded()
}

// A kit may only be overwritten when the key file holds every recorded key.
func TestKeyCheckKeepsTheKitWhileARecordedKeyIsMissing(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(3)
	lines, prints := keyLines(f.keyFile()), f.fingerprints()
	writeTestFile(t, f.keyPath, lines[0]+"\n"+lines[1]+"\n")

	out, err := f.keyCheck(lines[0] + typedEnd)
	if err == nil {
		t.Fatalf("key check succeeded:\n%s", out)
	}
	wantContains(t, out, "the kit lacks key "+prints[1], "lacks key "+prints[2], "Leave every copy of the kit as it is")
	if strings.Contains(out, "Copy the whole of") {
		t.Errorf("advises to overwrite the kit:\n%s", out)
	}
}

func TestKeyCheckRecordsALostKey(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(2)
	lines, prints := keyLines(f.keyFile()), f.fingerprints()
	writeTestFile(t, f.keyPath, lines[0]+"\n")

	out, err := f.keyCheck(lines[0] + typedEnd)
	if err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	wantContains(t, out, "Neither holds key "+prints[1], "are lost")
	f.wantRecorded(prints[0])
	if out, err := f.keyNew(pastesShownKit); err != nil {
		t.Fatalf("key new after the loss: %v\n%s", err, out)
	}
}

func TestKeyCheckWithNoKeyFile(t *testing.T) {
	f := newKeyFixture(t)
	f.newKeys(1)
	kit, prints := f.keyFile(), f.fingerprints()
	if err := os.Remove(f.keyPath); err != nil {
		t.Fatalf("remove: %v", err)
	}

	for name, c := range map[string]struct {
		terminal bool
		input    string
		want     string
	}{
		"a kit":                   {true, kit + typedEnd, "save the kit as " + f.keyPath},
		"a damaged kit":           {true, kit[:len(kit)-10] + typedEnd, "the kit: line 3"},
		"a pipe with nothing":     {false, "", "the pipe gave nothing"},
		"a pipe with blank lines": {false, "\n \n", "the pipe gave nothing"},
		"a closed terminal":       {true, "", "cancelled"},
		"Ctrl-C":                  {true, typedCancel, "cancelled"},
	} {
		t.Run(name, func(t *testing.T) {
			isTerminal = func(any) bool { return c.terminal }
			out, err := f.keyCheck(c.input)
			if err == nil {
				t.Fatalf("key check succeeded:\n%s", out)
			}
			wantContains(t, err.Error(), c.want)
			wantNoKey(t, out, err.Error())
			f.wantRecorded(prints...)
		})
	}

	isTerminal = func(any) bool { return true }
	out, err := f.keyCheck(typedEnd)
	if err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
	wantContains(t, out, "records that every key is lost", "everything encrypted so far is lost")
	f.wantRecorded()

	if out, err := f.keyNew(pastesShownKit); err != nil {
		t.Fatalf("key new after the loss: %v\n%s", err, out)
	}
	f.wantRecorded(f.fingerprints()...)
}

func TestKeyCommandsStopWhenToldTo(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	blocked, _ := io.Pipe()
	if _, err := readInterruptibly(ctx, blocked, readPipedKit); !errors.Is(err, errKitCancelled) {
		t.Fatalf("err = %v", err)
	}
}
