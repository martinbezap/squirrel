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
