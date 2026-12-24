package keys

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

var testDay = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

func mustAddKey(t *testing.T, content []byte) []byte {
	t.Helper()
	next, err := AddKey(content, testDay)
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func mustWrite(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := Write(path, content); err != nil {
		t.Fatal(err)
	}
}

func assertContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s changed: %d bytes, want %d", path, len(got), len(want))
	}
}

func assertOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(entries))
	for i, e := range entries {
		got[i] = e.Name()
	}
	if !slices.Equal(got, names) {
		t.Fatalf("%s holds %v, want %v", dir, got, names)
	}
}

func TestAddKeyStartsAKeyFile(t *testing.T) {
	content := string(mustAddKey(t, nil))
	lines := strings.Split(content, "\n")
	want := []string{
		"# squirrel key file. A copy of this file is the recovery kit.",
		"# key 1, created 2026-12-24",
	}
	if len(lines) != 4 || !slices.Equal(lines[:2], want) || !strings.HasPrefix(lines[2], "AGE-SECRET-KEY-PQ-1") || lines[3] != "" {
		t.Fatalf("a new key file has %d lines, starting %q", len(lines), lines[:2])
	}
	if got := len(mustParse(t, content).Fingerprints()); got != 1 {
		t.Fatalf("keys = %d, want 1", got)
	}
}

func TestAddKeyKeepsTheOldContent(t *testing.T) {
	for name, old := range map[string]string{
		"own file":             string(mustAddKey(t, nil)),
		"carriage returns":     "# mine\r\n\r\n" + testKey + "\r\n",
		"no newline at end":    testKey,
		"comments and no keys": "# nothing yet\n",
	} {
		t.Run(name, func(t *testing.T) {
			next := string(mustAddKey(t, []byte(old)))
			added, kept := strings.CutPrefix(next, old)
			if !kept {
				t.Fatal("the old content changed")
			}
			before, err := Parse([]byte(old))
			number := "1"
			if err == nil {
				number = "2"
				if got := mustParse(t, next).Fingerprints(); got[0] != before.Fingerprints()[0] {
					t.Fatal("the first key changed")
				}
			}
			if !strings.Contains(added, "# key "+number+", created 2026-12-24\nAGE-SECRET-KEY-PQ-1") {
				t.Fatalf("the new key lacks its number %s and date", number)
			}
		})
	}
}

func TestWriteCreatesAndExtends(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.txt")
	first := mustAddKey(t, nil)
	mustWrite(t, path, first)
	assertContent(t, path, first)
	assertOnly(t, dir, "key.txt")

	old := filepath.Join(dir, "old.txt")
	if err := os.Link(path, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	second := mustAddKey(t, first)
	mustWrite(t, path, second)
	assertContent(t, path, second)
	assertContent(t, old, first)
	assertOnly(t, dir, "key.txt", "old.txt")

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
}

func TestWriteRefusesToDropAKey(t *testing.T) {
	one := mustAddKey(t, nil)
	two := mustAddKey(t, one)
	other := mustAddKey(t, nil)
	keyLines := func(content []byte) []string {
		var lines []string
		for _, line := range strings.Split(string(content), "\n") {
			if strings.HasPrefix(line, "AGE-") {
				lines = append(lines, line+"\n")
			}
		}
		return lines
	}
	lines := keyLines(two)
	for name, next := range map[string]string{
		"lacks the last key": string(one),
		"another key":        string(other),
		"another order":      lines[1] + lines[0],
		"a key before them":  testKey + "\n" + string(two),
		"a key between them": lines[0] + testKey + "\n" + lines[1],
		"no key at all":      "# empty\n",
		"not a key file":     string(two) + "hello\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "key.txt")
			mustWrite(t, path, two)
			if err := Write(path, []byte(next)); err == nil {
				t.Fatal("Write succeeded")
			}
			assertContent(t, path, two)
			assertOnly(t, dir, "key.txt")
		})
	}
}

func TestWriteNamesTheKeyItWouldDrop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.txt")
	mustWrite(t, path, []byte(testKey+"\n"))
	want := "write key file " + path + ": the new content lacks key " + testKeyTag + " of the file there now, or moves it"
	if err := Write(path, mustAddKey(t, nil)); err == nil || err.Error() != want {
		t.Fatalf("Write = %v, want %q", err, want)
	}
}

func TestWriteOverAFileItCannotRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.txt")
	damaged := []byte(testKey + "\nAGE-SECRET-KEY-PQ-1QQQ\n")
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	want := "write key file " + path + ": the file there now can't be read as a key file: line 2: a hybrid key that is cut off or mistyped"
	if err := Write(path, []byte(testKey+"\n")); err == nil || err.Error() != want {
		t.Fatalf("Write = %v, want %q", err, want)
	}
	assertContent(t, path, damaged)
	assertOnly(t, dir, "key.txt")
}

func TestWriteOverAFileWithoutAKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, []byte(testKey+"\n"))
	assertContent(t, path, []byte(testKey+"\n"))
}

// A link to a file that is gone reads as missing while its name is taken,
// which is what a file that appears during a write looks like.
func TestWriteDoesNotReplaceANameThatIsTaken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key.txt")
	gone := filepath.Join(dir, "gone")
	if err := os.Symlink(gone, path); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := Write(path, mustAddKey(t, nil)); err == nil {
		t.Fatal("Write succeeded")
	}
	if got, err := os.Readlink(path); err != nil || got != gone {
		t.Fatalf("the link is now %q, %v", got, err)
	}
	assertOnly(t, dir, "key.txt")
}

func TestWriteFollowsASymlink(t *testing.T) {
	elsewhere, dir := t.TempDir(), t.TempDir()
	target := filepath.Join(elsewhere, "key.txt")
	path := filepath.Join(dir, "key.txt")
	first := mustAddKey(t, nil)
	mustWrite(t, target, first)
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	second := mustAddKey(t, first)
	mustWrite(t, path, second)
	assertContent(t, target, second)
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v, %v", info, err)
	}
	assertOnly(t, elsewhere, "key.txt")
}

func TestWriteInAReadOnlyFolderLeavesTheOldFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the folder stays writable")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "key.txt")
	first := mustAddKey(t, nil)
	mustWrite(t, path, first)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := Write(path, mustAddKey(t, first)); err == nil {
		t.Fatal("Write succeeded")
	}
	assertContent(t, path, first)
}

// A folder that can be written but not read cannot be flushed.
func TestWriteInAFolderItCannotReadChangesNothing(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the folder stays readable")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "key.txt")
	first := mustAddKey(t, nil)
	mustWrite(t, path, first)
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := Write(path, mustAddKey(t, first)); err == nil {
		t.Error("Write succeeded")
	}
	assertContent(t, path, first)
	if err := Write(filepath.Join(dir, "new.txt"), first); err == nil {
		t.Error("Write of a new file succeeded")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	assertOnly(t, dir, "key.txt")
}

func TestAFailedFlushSaysTheNewKeyFileIsInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.txt")
	first := mustAddKey(t, nil)
	mustWrite(t, path, first)
	second := mustAddKey(t, first)

	flush := flushFolder
	t.Cleanup(func() { flushFolder = flush })
	refused := errors.New("flush refused")
	flushFolder = func(*os.File) error { return refused }
	err := Write(path, second)

	want := "write key file " + path + ": the new key file is in place and the new kit is the right one, but its folder could not be flushed: flush refused"
	if !errors.Is(err, refused) || err.Error() != want {
		t.Errorf("Write = %v, want %q", err, want)
	}
	assertContent(t, path, second)
}

func encrypt(t *testing.T, to age.Recipient, plain string) []byte {
	t.Helper()
	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, to)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return sealed.Bytes()
}

func decrypt(sealed []byte, identities []age.Identity) (string, error) {
	r, err := age.Decrypt(bytes.NewReader(sealed), identities...)
	if err != nil {
		return "", err
	}
	plain, err := io.ReadAll(r)
	return string(plain), err
}

func TestFilesFromBeforeAndAfterANewKeyOpen(t *testing.T) {
	first := mustAddKey(t, nil)
	oneKey := mustParse(t, string(first))
	twoKeys := mustParse(t, string(mustAddKey(t, first)))
	before := encrypt(t, oneKey.Recipient(), "before")
	after := encrypt(t, twoKeys.Recipient(), "after")

	for want, sealed := range map[string][]byte{"before": before, "after": after} {
		if got, err := decrypt(sealed, twoKeys.Identities()); err != nil || got != want {
			t.Errorf("decrypt %s = %q, %v", want, got, err)
		}
	}
	if _, err := decrypt(after, oneKey.Identities()); err == nil {
		t.Error("the old key opens a file written after the new one")
	}
	if oneKey.NamingKey() != twoKeys.NamingKey() {
		t.Error("adding a key changed the naming key")
	}
}
