package status

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

type keysFixture struct {
	t       *testing.T
	s       *store.Store
	cfg     *config.Config
	keyPath string
	// content is the key file as written; prints names its two keys.
	content []byte
	prints  []string
}

func newKeysFixture(t *testing.T) *keysFixture {
	t.Helper()
	dir := t.TempDir()
	f := &keysFixture{
		t: t,
		s: setupStore(t),
		cfg: &config.Config{
			Path: filepath.Join(dir, "config.toml"),
			Destinations: map[string]*config.Destination{
				"cloudbox": {Name: "cloudbox", Type: "sftp", Layout: config.LayoutPacked, Encrypted: true},
			},
		},
		keyPath: filepath.Join(dir, "key.txt"),
	}
	for range 2 {
		next, err := keys.AddKey(f.content, time.Now())
		if err != nil {
			t.Fatalf("AddKey: %v", err)
		}
		f.content = next
	}
	k, err := keys.Parse(f.content)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	f.prints = k.Fingerprints()
	return f
}

func (f *keysFixture) writeKeyFile(content []byte, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(f.keyPath, content, mode); err != nil {
		f.t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(f.keyPath, mode); err != nil {
		f.t.Fatalf("chmod: %v", err)
	}
}

func (f *keysFixture) record(fingerprints ...string) {
	f.t.Helper()
	if _, err := f.s.RecordKitCheck(context.Background(), fingerprints); err != nil {
		f.t.Fatalf("RecordKitCheck: %v", err)
	}
}

func (f *keysFixture) keys(after time.Duration) Keys {
	f.t.Helper()
	k, _, err := buildKeys(context.Background(), f.s, f.cfg, time.Now().Add(after))
	if err != nil {
		f.t.Fatalf("buildKeys: %v", err)
	}
	return k
}

func (f *keysFixture) wantReminder(after time.Duration, want string) {
	f.t.Helper()
	k := f.keys(after)
	if len(k.Warnings) != 0 {
		f.t.Fatalf("warnings = %v", k.Warnings)
	}
	if want = f.fill(want); k.Reminder != want {
		f.t.Fatalf("reminder = %q, want %q", k.Reminder, want)
	}
}

func (f *keysFixture) wantWarning(want string) {
	f.t.Helper()
	k := f.keys(0)
	if want = f.fill(want); len(k.Warnings) != 1 || k.Warnings[0] != want {
		f.t.Fatalf("warnings = %q, want %q", k.Warnings, want)
	}
}

// fill puts the key file's path and its two keys into a message.
func (f *keysFixture) fill(message string) string {
	return strings.NewReplacer("{path}", f.keyPath, "{1}", f.prints[0], "{2}", f.prints[1]).Replace(message)
}

// Every line about the key file and the kit is written out whole, once.
const (
	noKeyYet     = "there is no key at {path}: save your recovery kit there, or for a first setup run `squirrel key new`"
	noKeyFile    = "there is no key at {path}, and a kit check recorded keys {1}, {2}: save your recovery kit there, then run `squirrel key check`"
	lackingOne   = "the key file {path} lacks key {2}, which a kit check recorded: copy what is missing in from a kit that holds it, each line to its place. If no copy holds it, save the key file as a new kit and run `squirrel key check`, which records it as lost"
	howToRepair  = ": keep a copy of the file outside every volume. A key is one line, without quotes, in a plain text file (not UTF-16): correct the named line, from your recovery kit if you have it, and take that line alone out only if it can't be corrected. Then run `squirrel key check`"
	makeReadable = ": make the file readable, or connect the disk it lies on"
)

const day = 24 * time.Hour

func TestKitCheckReminderAppearsAndClears(t *testing.T) {
	f := newKeysFixture(t)
	f.wantReminder(0, noKeyYet)

	f.writeKeyFile(f.content, 0o600)
	f.wantReminder(0, "kit check due (last: never): run `squirrel key check`")

	f.record(f.prints...)
	f.wantReminder(0, "")
	f.wantReminder(30*day-time.Hour, "")
	f.wantReminder(34*day+time.Hour, "kit check due (last: 34 days ago): run `squirrel key check`")

	f.record(f.prints...)
	f.wantReminder(0, "")
}

// A crash between writing the key file and recording its kit leaves a key no
// check has seen.
func TestKitCheckReminderForAKeyNoCheckSaw(t *testing.T) {
	f := newKeysFixture(t)
	f.writeKeyFile(f.content, 0o600)
	f.record(f.prints[0])
	f.wantReminder(0, "kit check due (the key file holds a key no check has seen): run `squirrel key check`")
}

func TestKeyWarnings(t *testing.T) {
	f := newKeysFixture(t)
	f.record(f.prints...)
	f.wantWarning(noKeyFile)

	second := strings.Index(string(f.content), "# key 2")
	f.writeKeyFile(f.content[:second], 0o600)
	f.wantWarning(lackingOne)

	f.writeKeyFile(f.content[:len(f.content)-10], 0o600)
	f.wantWarning("key file {path}: line 5: a hybrid key that is cut off or mistyped" + howToRepair)

	f.writeKeyFile(f.content, 0o640)
	f.wantWarning("other users can read the key file {path}: run `chmod 600` on it")

	f.writeKeyFile(f.content, 0o600)
	f.wantReminder(0, "")
}

func TestKeyWarningsAreAmberAndTheReminderIsNot(t *testing.T) {
	f := newKeysFixture(t)
	f.writeKeyFile(f.content, 0o600)
	rep, err := Build(context.Background(), f.s, f.cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rep.Keys.Reminder == "" || rep.Level() != LevelNeutral {
		t.Fatalf("reminder %q, level %v: the reminder must change no level", rep.Keys.Reminder, rep.Level())
	}

	f.writeKeyFile(f.content, 0o644)
	if rep, err = Build(context.Background(), f.s, f.cfg); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rep.Level() != LevelWarn {
		t.Fatalf("level = %v, want amber", rep.Level())
	}
}

// Offload counts a file only when the key file holds and the last kit check
// lists every key it needs, however old the check, and says which one lacks
// what and how to get it back.
func TestKeyRefusal(t *testing.T) {
	f := newKeysFixture(t)
	first := f.content[:strings.Index(string(f.content), "# key 2")]
	both := store.KitCheck{AtNs: 1, Fingerprints: f.prints}
	firstOnly := store.KitCheck{AtNs: 1, Fingerprints: f.prints[:1]}
	const (
		copyIn   = "copy what is missing into {path} from a kit that holds it, then run `squirrel key check`. "
		saveKit  = "there is no key at {path}: save your recovery kit there, then run `squirrel key check`. "
		neither  = "needs key {2}, which neither the key file nor the last kit check holds"
		fileOnly = "needs key {2}, which the key file lacks"
	)
	onwards := "If" + strings.TrimPrefix(NoKitHoldsIt, "if")

	for name, c := range map[string]struct {
		content         []byte
		check           store.KitCheck
		summary, advice string
	}{
		"a match, however old":        {f.content, both, "", ""},
		"a key only the check holds":  {first, both, fileOnly, copyIn + onwards},
		"a key recorded as lost":      {first, firstOnly, neither, copyIn + onwards},
		"a key no check has seen":     {f.content, firstOnly, "needs key {2}, which the last kit check lacks", "run `squirrel key check`"},
		"no check at all":             {f.content, store.KitCheck{}, "needs keys {1}, {2}, which the last kit check lacks", "run `squirrel key check`"},
		"no key file":                 {nil, both, "needs keys {1}, {2}, which the key file lacks", saveKit + onwards},
		"no key file, every key lost": {nil, store.KitCheck{AtNs: 1}, "needs keys {1}, {2}, which neither the key file nor the last kit check holds", saveKit + onwards},
		"a damaged file": {[]byte("not a key\n"), both, "needs keys {1}, {2}, which the key file lacks",
			"key file {path}: line 1: neither a key, a comment nor blank; look for invisible characters, such as a byte order mark" + howToRepair + ". " + onwards},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.RemoveAll(f.keyPath); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if c.content != nil {
				f.writeKeyFile(c.content, 0o600)
			}
			summary, advice := keyRefusal(InspectKeyFile(f.keyPath), c.check)(f.prints)
			if summary != f.fill(c.summary) || advice != f.fill(c.advice) {
				t.Errorf("refusal = %q / %q, want %q / %q", summary, advice, f.fill(c.summary), f.fill(c.advice))
			}
		})
	}
}

// However a file fails to parse, the same line answers it: a key in an odd
// format is still a key.
func TestKeyFileThatDoesNotParseGetsOneLine(t *testing.T) {
	f := newKeysFixture(t)
	var lines []string
	for line := range strings.Lines(string(f.content)) {
		if strings.HasPrefix(line, "AGE-SECRET-KEY") {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	utf16 := "\xff\xfe"
	for _, c := range string(f.content) {
		utf16 += string([]byte{byte(c), 0})
	}

	for name, content := range map[string]string{
		"a key cut off":         lines[0] + "\n" + lines[1][:len(lines[1])-10],
		"both keys on one line": lines[0] + lines[1],
		"a key in a comment":    "# " + lines[0] + "\n",
		"a repeated key":        lines[0] + "\n" + lines[0],
		"a wrapped key":         lines[0][:40] + "\n" + lines[0][40:],
		"a key in quotes":       `"` + lines[0] + `"`,
		"a UTF-16 file":         utf16,
		"no key at all":         "not a key\n",
	} {
		t.Run(name, func(t *testing.T) {
			f.writeKeyFile([]byte(content), 0o600)
			file := InspectKeyFile(f.keyPath)
			_, parseErr := keys.Parse([]byte(content))
			want := fmt.Sprintf("key file %s: %v%s", f.keyPath, parseErr, howToRepair)
			if got := file.Trouble(); got != want {
				t.Errorf("trouble = %q, want %q", got, want)
			}
			if file.NoKey() {
				t.Errorf("counts as no key file")
			}
		})
	}
}

// A disk that is not connected still holds the key file, so it must not read as
// missing.
func TestKeyFileLinkedToNothingAsksForTheDisk(t *testing.T) {
	f := newKeysFixture(t)
	f.record(f.prints...)
	target := filepath.Join(t.TempDir(), "unplugged", "key.txt")
	if err := os.Symlink(target, f.keyPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	f.wantWarning("key file {path}: it links to " + target + ", which is not there" + makeReadable)
}

func TestBlankKeyFileCountsAsNone(t *testing.T) {
	f := newKeysFixture(t)
	for _, content := range []string{"", "# a comment\n\n"} {
		f.writeKeyFile([]byte(content), 0o600)
		f.wantReminder(0, noKeyYet)
	}
	f.record(f.prints...)
	f.wantWarning(noKeyFile)
}

func TestKeyFileThatCannotBeReadOnlyNeedsToBeReadable(t *testing.T) {
	f := newKeysFixture(t)
	f.record(f.prints...)
	f.writeKeyFile(f.content, 0o000)
	if _, err := os.ReadFile(f.keyPath); err == nil {
		t.Skip("this user reads a file without permission to")
	}
	f.wantWarning("key file {path}: open {path}: permission denied" + makeReadable)
}

func TestNoKeyLinesWithoutEncryptionAndKeyFile(t *testing.T) {
	f := newKeysFixture(t)
	f.cfg.Destinations["cloudbox"].Encrypted = false
	f.record(f.prints...)
	if k := f.keys(0); len(k.Warnings) != 0 || k.Reminder != "" {
		t.Fatalf("keys = %+v, want nothing", k)
	}

	// With a key file the warnings show, and the reminder stays away.
	f.writeKeyFile(f.content[:strings.Index(string(f.content), "# key 2")], 0o600)
	f.wantWarning(lackingOne)
	f.writeKeyFile(f.content, 0o600)
	f.wantReminder(40*day, "")
}
