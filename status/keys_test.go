package status

import (
	"context"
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
	k, err := buildKeys(context.Background(), f.s, f.cfg, time.Now().Add(after))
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
	if want == "" && k.Reminder != "" || !strings.Contains(k.Reminder, want) {
		f.t.Fatalf("reminder = %q, want %q", k.Reminder, want)
	}
}

func (f *keysFixture) wantWarning(wants ...string) {
	f.t.Helper()
	k := f.keys(0)
	if len(k.Warnings) != 1 {
		f.t.Fatalf("warnings = %v, want one", k.Warnings)
	}
	for _, want := range wants {
		if !strings.Contains(k.Warnings[0], want) {
			f.t.Fatalf("warning = %q, want %q", k.Warnings[0], want)
		}
	}
	if strings.Contains(k.Warnings[0], "AGE-SECRET-KEY-PQ-1") {
		f.t.Fatalf("key material in %q", k.Warnings[0])
	}
}

const day = 24 * time.Hour

func TestKitCheckReminderAppearsAndClears(t *testing.T) {
	f := newKeysFixture(t)
	f.wantReminder(0, "squirrel key new")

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
	f.wantReminder(0, "a key no check has seen")
}

func TestKeyWarnings(t *testing.T) {
	f := newKeysFixture(t)
	f.record(f.prints...)
	f.wantWarning("there is no key at", f.prints[0], f.prints[1], "save your recovery kit")

	second := strings.Index(string(f.content), "# key 2")
	f.writeKeyFile(f.content[:second], 0o600)
	f.wantWarning("lacks key "+f.prints[1], "copy what is missing in")

	f.writeKeyFile(f.content[:len(f.content)-10], 0o600)
	f.wantWarning("line 5", "keep a copy of the file")

	f.writeKeyFile(f.content, 0o640)
	f.wantWarning("other users can read", "chmod 600")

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
			want := ": keep a copy of the file, correct that line from your recovery kit or take only that line out, then run `squirrel key check`"
			if got := file.Trouble(); !strings.HasSuffix(got, want) || strings.Contains(got, "AGE-SECRET-KEY-PQ-1") {
				t.Errorf("trouble = %q", got)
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
	f.wantWarning("links to "+target+", which is not there", "make the file readable, or connect the disk")
}

func TestBlankKeyFileCountsAsNone(t *testing.T) {
	f := newKeysFixture(t)
	for _, content := range []string{"", "# a comment\n\n"} {
		f.writeKeyFile([]byte(content), 0o600)
		f.wantReminder(0, "there is no key at "+f.keyPath+": save your recovery kit there, or for a first setup")
	}
	f.record(f.prints...)
	f.wantWarning("there is no key at", f.prints[0], "save your recovery kit there")
}

func TestKeyFileThatCannotBeReadOnlyNeedsToBeReadable(t *testing.T) {
	f := newKeysFixture(t)
	f.record(f.prints...)
	f.writeKeyFile(f.content, 0o000)
	if _, err := os.ReadFile(f.keyPath); err == nil {
		t.Skip("this user reads a file without permission to")
	}
	f.wantWarning("permission denied: make the file readable")
	for _, advice := range []string{"recovery kit", "aside"} {
		if w := f.keys(0).Warnings[0]; strings.Contains(w, advice) {
			t.Errorf("warning says %q: %q", advice, w)
		}
	}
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
	f.wantWarning("lacks key " + f.prints[1])
	f.writeKeyFile(f.content, 0o600)
	f.wantReminder(40*day, "")
}
