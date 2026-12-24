package keys

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A made-up classic key: squirrel refuses one by its prefix alone.
const classicKey = "AGE-SECRET-KEY-1QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE"

// secretBody is testKey without its prefix, the part no error may show.
var secretBody = strings.TrimPrefix(testKey, "AGE-SECRET-KEY-PQ-1")

func assertNoKeyMaterial(t *testing.T, err error) {
	t.Helper()
	const window = 6
	message := strings.ToUpper(err.Error())
	for _, secret := range []string{secretBody, strings.TrimPrefix(classicKey, "AGE-SECRET-KEY-1")} {
		for i := 0; i+window <= len(secret); i++ {
			if part := secret[i : i+window]; strings.Contains(message, part) {
				t.Errorf("the error shows key material %q: %v", part, err)
				return
			}
		}
	}
}

func TestRefusalsNameTheLineAndNoKeyMaterial(t *testing.T) {
	recipient := mustParse(t, testKey).Recipient().String()
	for name, line := range map[string]string{
		"classic key":            classicKey,
		"recipient":              recipient,
		"cut off":                testKey[:len(testKey)-5],
		"cut to its prefix":      testKey[:len("AGE-SECRET-KEY-PQ-1")],
		"cut inside its prefix":  testKey[:len("AGE-SECRET-KEY-PQ")],
		"mistyped":               testKey[:30] + "B" + testKey[31:],
		"lower case":             strings.ToLower(testKey),
		"two keys on one line":   testKey + " " + testKey,
		"a comment after it":     testKey + " # mine",
		"words before it":        "the key is " + testKey,
		"the body alone":         secretBody,
		"byte order mark":        "\ufeff" + testKey,
		"broken over two lines":  testKey[:40] + "\n" + testKey[40:],
		"a bech32 separator end": secretBody + "1qqqqqqq",
	} {
		t.Run(name, func(t *testing.T) {
			content := []byte("# squirrel key file\n" + testKey + "\n" + line + "\n")
			path := filepath.Join(t.TempDir(), "key.txt")
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			_, parseErr := Parse(content)
			_, readErr := Read(path)
			_, addErr := AddKey(content, testDay)
			for call, err := range map[string]error{
				"Parse":             parseErr,
				"Read":              readErr,
				"AddKey":            addErr,
				"Write of the line": Write(filepath.Join(t.TempDir(), "key.txt"), content),
				"Write over it":     Write(path, []byte(testKey+"\n")),
			} {
				if err == nil {
					t.Fatalf("%s accepted the line", call)
				}
				if !strings.Contains(err.Error(), "line 3: ") {
					t.Errorf("%s = %v, want it to name line 3", call, err)
				}
				assertNoKeyMaterial(t, err)
			}
			assertContent(t, path, content)
		})
	}
}

func TestRefusedWritesShowNoKeyMaterial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.txt")
	mustWrite(t, path, []byte(testKey+"\n"))
	for _, next := range [][]byte{mustAddKey(t, nil), []byte("# no key\n")} {
		err := Write(path, next)
		if err == nil {
			t.Fatal("Write succeeded")
		}
		assertNoKeyMaterial(t, err)
	}
}

// Each form hides testKey, the second key of a file, in a comment, as a
// password manager that joins lines or changes line ends would.
func TestAKeyInsideACommentIsRefused(t *testing.T) {
	first := mustAddKey(t, nil)
	whole := string(first) + "# key 2, created 2027-03-02\n" + testKey + "\n"
	joined := func(with string) string {
		return strings.ReplaceAll(strings.TrimSuffix(whole, "\n"), "\n", with)
	}
	for name, tc := range map[string]struct {
		content string
		line    string
	}{
		"the key on its comment, by a space": {strings.Replace(whole, "03-02\n", "03-02 ", 1), "4"},
		"the key on its comment, by nothing": {strings.Replace(whole, "03-02\n", "03-02", 1), "4"},
		"all lines joined by a space":        {joined(" "), "1"},
		"all lines joined by nothing":        {joined(""), "1"},
		"carriage returns alone":             {joined("\r"), "1"},
		"line separators":                    {joined("\u2028"), "1"},
		"next line characters":               {joined("\u0085"), "1"},
		"lower case":                         {string(first) + "  # " + strings.ToLower(testKey) + "\n", "4"},
		"a key commented out":                {string(first) + "#" + testKey + "\n", "4"},
	} {
		t.Run(name, func(t *testing.T) {
			want := "line " + tc.line + ": a key inside a comment; put it on a line of its own"
			content := []byte(tc.content)
			path := filepath.Join(t.TempDir(), "key.txt")
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			_, parseErr := Parse(content)
			_, addErr := AddKey(content, testDay)
			for call, err := range map[string]error{
				"Parse":         parseErr,
				"AddKey":        addErr,
				"Write of it":   Write(filepath.Join(t.TempDir(), "key.txt"), content),
				"Write over it": Write(path, first),
			} {
				if err == nil || !strings.HasSuffix(err.Error(), want) {
					t.Errorf("%s = %v, want %q", call, err, want)
					continue
				}
				assertNoKeyMaterial(t, err)
			}
			assertContent(t, path, content)
		})
	}
}

func TestARepeatedKeyIsRefused(t *testing.T) {
	two := mustAddKey(t, []byte(testKey+"\n"))
	repeated := []byte(string(two) + "\n# pasted again\n" + testKey + "\n")
	const want = "line 6 repeats the key of line 1; delete line 6"

	path := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(path, repeated, 0o600); err != nil {
		t.Fatal(err)
	}
	_, parseErr := Parse(repeated)
	_, addErr := AddKey(repeated, testDay)
	for call, err := range map[string]error{
		"Parse":         parseErr,
		"AddKey":        addErr,
		"Write of it":   Write(filepath.Join(t.TempDir(), "key.txt"), repeated),
		"Write over it": Write(path, two),
	} {
		if err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("%s = %v, want %q", call, err, want)
			continue
		}
		assertNoKeyMaterial(t, err)
	}
	assertContent(t, path, repeated)
}

// Every refusal of a line is written out whole, once; the whole message is
// compared, since age's own errors quote their input.
func TestRefusalMessages(t *testing.T) {
	const neither = "line 1: neither a key, a comment nor blank; look for invisible characters, such as a byte order mark"
	for name, tc := range map[string]struct{ content, want string }{
		"no key":          {"# a comment\n", "no key in it"},
		"mistyped key":    {testKey[:30] + "B" + testKey[31:], "line 1: a hybrid key that is cut off or mistyped"},
		"classic key":     {classicKey, "line 1: a classic X25519 key; only hybrid post-quantum keys are accepted"},
		"public key":      {"age1example", "line 1: a public key (recipient) where a secret key belongs"},
		"byte order mark": {"\ufeff" + testKey, neither},
		"key in comment":  {"# " + testKey, "line 1: a key inside a comment; put it on a line of its own"},
		"repeated key":    {testKey + "\n" + testKey, "line 2 repeats the key of line 1; delete line 2"},
	} {
		if _, err := Parse([]byte(tc.content)); err == nil || err.Error() != tc.want {
			t.Errorf("%s: Parse = %v, want %q", name, err, tc.want)
		}
	}
}
