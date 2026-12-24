package main

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/status"
)

// Every message of the key commands is written out whole, once. The lines they
// share with `status` are written out in the tests of package status.
const (
	typedPrompt = `Paste the recovery kit from your password manager, then press Ctrl-D (Ctrl-C gives up).
The paste is not shown.
`
	noKeyPrompt = `There is no key at {path}. Paste your recovery kit, then press Ctrl-D.
Ctrl-D with nothing pasted records that there is no kit either. Ctrl-C gives up.
`
	differenceAdvice = `Nothing is recorded. Keep both. If this is this machine's kit, copy each key that
the key file lacks into it, and put the key file's lines in the order the keys
were created, which their comments date. Then save the key file as a new kit in
your password manager and check that one.
`
	firstKit = `This is your recovery kit, all of what {path} will hold. Store it in your
password manager as a new entry, and keep the entries you have.
If you already have a recovery kit, press Ctrl-C and save that one as the key
file instead.

`
	laterKit = `This is your recovery kit, all of what {path} will hold. Store it in your
password manager as a new entry, and keep the entries you have.

`
	pastePrompt = `
Paste the kit from your password manager, then press Ctrl-D (Ctrl-C gives up).
The paste is not shown.
`
	written = `
The paste matches. The key is written to {path}.
Recorded as run #{run}.

Keep this kit in your password manager.
Beside it, keep the config file, the server login, the host key line and every
{ env = … } secret. If the kit and {path} are both lost, nothing encrypted can ever be opened.
`
	notUsed = ": no key was written, so the new key in the kit shown is not used"
)

// said runs a key command and returns both streams, without carriage returns,
// and the error's message.
func (f keyFixture) said(in io.Reader, args ...string) (stdout, stderr, failure string) {
	f.t.Helper()
	var out, errOut bytes.Buffer
	if typing, ok := in.(*typist); ok {
		typing.shown = &out
	}
	root := newRootCmd()
	root.SetIn(in)
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"--config", f.configPath, "key"}, args...))
	if err := root.Execute(); err != nil {
		failure = err.Error()
	}
	plain := func(b bytes.Buffer) string { return strings.ReplaceAll(b.String(), "\r", "") }
	return plain(out), plain(errOut), failure
}

func typing(answers ...func(string) string) *typist { return &typist{answers: answers} }

func (f keyFixture) fill(text string, pairs ...string) string {
	return strings.NewReplacer(append(pairs, "{path}", f.keyPath)...).Replace(text)
}

func wantMessage(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("message:\n%q\nwant:\n%q", got, want)
	}
}

// withKeys is a fixture whose key file holds the keys of file and whose newest
// kit check holds those of recorded; "" leaves either out.
func withKeys(t *testing.T, pool keyPool, file, recorded string) keyFixture {
	t.Helper()
	f := newKeyFixture(t)
	if file != "" {
		writeTestFile(t, f.keyPath, pool.file(file))
		if err := os.Chmod(f.keyPath, 0o600); err != nil {
			t.Fatalf("chmod: %v", err)
		}
	}
	if recorded != "" {
		f.record(pool.prints(recorded))
	}
	return f
}

func TestKeyCheckMessagesAboutADifference(t *testing.T) {
	useFakeTerminal(t)
	pool := newKeyPool(t)
	for name, c := range map[string]struct{ file, recorded, kit, list string }{
		"an older kit": {"B", "AB", "A", `  the kit lacks key {B} (recorded by an earlier check)
  the key file lacks key {A} (recorded by an earlier check)
  the first key differs: {B} in the key file, {A} in the kit
  the last key differs: {B} in the key file, {A} in the kit
`},
		"a kit that lacks the last key": {"AB", "", "A", `  the kit lacks key {B}
  the last key differs: {B} in the key file, {A} in the kit
`},
		"a key file that lacks the last key": {"A", "AB", "AB", `  the key file lacks key {B} (recorded by an earlier check)
  the last key differs: {A} in the key file, {B} in the kit
`},
		"another order": {"BA", "AB", "AB", `  the first key differs: {B} in the key file, {A} in the kit
  the last key differs: {A} in the key file, {B} in the kit
`},
		"other keys": {"A", "A", "Y", `  the kit lacks key {A} (recorded by an earlier check)
  the key file lacks key {Y}
  the first key differs: {A} in the key file, {Y} in the kit
  the last key differs: {A} in the key file, {Y} in the kit
`},
	} {
		t.Run(name, func(t *testing.T) {
			f := withKeys(t, pool, c.file, c.recorded)
			before, _ := f.recorded()
			stdout, _, failure := f.said(strings.NewReader(pool.file(c.kit)+typedEnd), "check")
			wantMessage(t, stdout, f.fill("The kit and {path} differ:\n"+c.list+differenceAdvice,
				"{A}", pool.prints("A")[0], "{B}", pool.prints("B")[0], "{Y}", pool.prints("Y")[0]))
			wantMessage(t, failure, "the kit and the key file differ")
			if after, _ := f.recorded(); after.AtNs != before.AtNs {
				t.Fatalf("a mismatch was recorded")
			}
		})
	}
}

func TestKeyCheckMessagesAboutAMatch(t *testing.T) {
	useFakeTerminal(t)
	pool := newKeyPool(t)
	f := withKeys(t, pool, "A", "")

	stdout, stderr, failure := f.said(strings.NewReader(pool.file("A")+typedEnd), "check")
	wantMessage(t, stderr, typedPrompt)
	wantMessage(t, failure, "")
	wantMessage(t, stdout, f.fill("The kit matches {path}: key {A}. Recorded as run #1.\n", "{A}", pool.prints("A")[0]))

	f.record(pool.prints("ABC"))
	stdout, _, _ = f.said(strings.NewReader(pool.file("A")+typedEnd), "check")
	wantMessage(t, stdout, f.fill(`The kit matches {path}: key {A}. Recorded as run #3.
Neither holds keys {B}, {C}, which an earlier check recorded. Files that need it
can't be restored without a copy that holds it: copy it from there into the key
file and check again. `+"`offload`"+` waits for the next `+"`squirrel verify`"+`.
`, "{A}", pool.prints("A")[0], "{B}", pool.prints("B")[0], "{C}", pool.prints("C")[0]))
}

func TestKeyCheckMessagesWithoutAKitOrAKeyFile(t *testing.T) {
	useFakeTerminal(t)
	pool := newKeyPool(t)
	const saveIt = "save the kit as {path}, readable only by you, then run `squirrel key check` again"
	for name, c := range map[string]struct{ file, recorded, kit, want string }{
		"nothing pasted": {"A", "A", "", "the kit: no key in it; nothing is recorded. With no kit left, save the key file as a new one and check that"},
		"a damaged kit":  {"A", "A", "not a key", "the kit: line 1: neither a key, a comment nor blank; look for invisible characters, such as a byte order mark; nothing is recorded"},
		"a damaged kit and no key file": {"", "A", "not a key",
			"the kit: line 1: neither a key, a comment nor blank; look for invisible characters, such as a byte order mark; nothing is recorded"},
		"a kit":                  {"", "AB", pool.file("AB"), "there is no key file to compare with: " + saveIt},
		"a kit that lacks a key": {"", "AB", pool.file("A"), "there is no key file to compare with: the kit lacks key {B}, which a kit check recorded: look for a copy that holds it. If there is none, " + saveIt},
		"a kit of other keys":    {"", "AB", pool.file("Y"), "there is no key file to compare with: the kit lacks keys {A}, {B}, which a kit check recorded: look for a copy that holds it. If there is none, " + saveIt},
	} {
		t.Run(name, func(t *testing.T) {
			f := withKeys(t, pool, c.file, c.recorded)
			stdout, _, failure := f.said(strings.NewReader(c.kit+typedEnd), "check")
			wantMessage(t, stdout, "")
			wantMessage(t, failure, f.fill(c.want, "{A}", pool.prints("A")[0], "{B}", pool.prints("B")[0]))
		})
	}

	f := withKeys(t, pool, "", "A")
	stdout, stderr, failure := f.said(typing(types(typedEnd)), "check")
	wantMessage(t, strings.TrimSuffix(stderr, "Error: "+failure+"\n"), f.fill(noKeyPrompt))
	wantMessage(t, stdout, `Recorded as run #2: there is no key file and no kit.
`+"`squirrel key new` makes a new key; push with it to an empty root.\n"+
		"Files that need a lost key can't be restored, and `offload` waits for the next\n`squirrel verify`.\n")

	isTerminal = func(any) bool { return false }
	_, _, failure = f.said(strings.NewReader(""), "check")
	wantMessage(t, failure, "the pipe gave nothing, so nothing is recorded: check that your password manager's tool works. With neither a key file nor a kit, run `squirrel key check` in a terminal and press Ctrl-D")
}

func TestKeyNewMessages(t *testing.T) {
	useFakeTerminal(t)
	f := newKeyFixture(t)
	var kit string
	keep := func(shown string) string {
		kit = strings.ReplaceAll(shownKit(shown), "\r\n", "\n")
		return kit + typedEnd
	}

	stdout, _, failure := f.said(typing(types("not a key"+typedEnd), types(typedEnd), keep), "new")
	wantMessage(t, failure, "")
	wrong := func(problem string) string {
		return "\nThat is not the kit shown above: " + problem + ". Nothing is written yet.\n" + pastePrompt
	}
	wantMessage(t, stdout, f.fill(firstKit+kit+pastePrompt+
		wrong("line 1: neither a key, a comment nor blank; look for invisible characters, such as a byte order mark")+
		wrong("no key in it")+written, "{run}", "1"))

	first := kit
	stdout, _, _ = f.said(typing(types(first+typedEnd), keep), "new")
	wantMessage(t, stdout, f.fill(laterKit+kit+pastePrompt+wrong("it holds other keys")+written, "{run}", "2"))
}

func TestKeyNewRefusals(t *testing.T) {
	useFakeTerminal(t)
	pool := newKeyPool(t)

	f := withKeys(t, pool, "A", "A")
	_, _, failure := f.said(typing(types(typedCancel)), "new")
	wantMessage(t, failure, "cancelled"+notUsed)

	_, _, failure = f.said(typing(whileWaiting(func() { writeTestFile(t, f.keyPath, pool.file("AB")) }, pastesShownKit)), "new")
	wantMessage(t, failure, f.fill("{path} changed while the command waited"+notUsed))

	_, _, failure = f.said(typing(whileWaiting(func() { f.record(pool.prints("ABC")) }, pastesShownKit)), "new")
	wantMessage(t, failure, f.fill("a kit check recorded key {C}, which {path} lacks"+notUsed, "{C}", pool.prints("C")[0]))

	_, _, failure = f.said(typing(), "new")
	recorded, _ := f.recorded()
	wantMessage(t, failure, "no new key: "+status.InspectKeyFile(f.keyPath).LackingLine(recorded))

	writeTestFile(t, f.configPath, "db = \""+f.dbPath+"\"\n[volumes.home]\npath = \""+filepath.Dir(f.configPath)+"\"\n")
	if err := os.Remove(f.keyPath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	_, _, failure = f.said(typing(), "new")
	wantMessage(t, failure, f.fill(`the key file {path} would lie in volume "home", which would copy it: move the config out of every volume and name it with --config or SQUIRREL_CONFIG`))

	for _, command := range []string{"new", "check"} {
		_, _, failure = f.said(typing(), command, "an argument")
		wantMessage(t, failure, "`squirrel key "+command+"` takes no arguments: a key is never typed on a command line. If you typed one there, remove it from your shell history")
	}

	isTerminal = func(any) bool { return false }
	_, _, failure = f.said(typing(), "new")
	wantMessage(t, failure, "`squirrel key new` runs only in a terminal: it shows the recovery kit and waits for you to paste it back")
}

func TestKeyNewMessagesWhenSavingFails(t *testing.T) {
	useFakeTerminal(t)

	f := newKeyFixture(t)
	f.newKeys(1)
	refuseRuns := func() {
		db, err := sql.Open("sqlite", f.dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer db.Close()
		if _, err := db.ExecContext(context.Background(), "CREATE TRIGGER refuse BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT, 'refused'); END"); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
	}
	_, _, failure := f.said(typing(whileWaiting(refuseRuns, pastesShownKit)), "new")
	if !strings.HasPrefix(failure, "the key is written, but the kit check was not recorded: ") ||
		!strings.HasSuffix(failure, ". Run `squirrel key check`") {
		t.Errorf("failure = %q", failure)
	}

	folder := filepath.Dir(f.keyPath)
	f.dbPath = filepath.Join(t.TempDir(), "index.db")
	writeTestFile(t, f.configPath, "db = \""+f.dbPath+"\"\n")
	if err := os.Chmod(folder, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
	_, _, failure = f.said(typing(pastesShownKit), "new")
	if !strings.HasPrefix(failure, f.fill("write key file {path}: ")) ||
		!strings.HasSuffix(failure, ": permission denied. Keep the kit you saved and run `squirrel key check`: it says whether the key file holds its keys") {
		t.Errorf("failure = %q", failure)
	}
}
