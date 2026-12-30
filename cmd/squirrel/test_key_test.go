package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/mbertschler/squirrel/keys"
)

// testKeyText is a key file with one post-quantum key, for tests of encrypted
// destinations whose subject is something other than keys.
const testKeyText = "AGE-SECRET-KEY-PQ-17USVN837Y6L9SGY3TA9NYJLNTXQRE3W9G4JV32YG54MGXELCQ6ZSDVXHLM\n"

// writeTestKey puts testKeyText beside configPath.
func writeTestKey(t *testing.T, configPath string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(configPath), "key.txt"), []byte(testKeyText), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
}

// giveCheckedTestKey writes the test key and records a kit check of it, as
// offload asks of an encrypted destination.
func giveCheckedTestKey(t *testing.T, configPath string) {
	t.Helper()
	writeTestKey(t, configPath)
	if out, err := (keyFixture{t: t, configPath: configPath}).keyCheck(testKeyText); err != nil {
		t.Fatalf("key check: %v\n%s", err, out)
	}
}

// sealsContent reports whether the object at path decrypts under the test key
// to content, padding aside.
func sealsContent(t *testing.T, path string, content []byte) bool {
	t.Helper()
	k, err := keys.Parse([]byte(testKeyText))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := age.Decrypt(bytes.NewReader(readTestFile(t, path)), k.Identities()...)
	if err != nil {
		return false
	}
	opened, err := io.ReadAll(plain)
	if err != nil {
		t.Fatalf("decrypt %s: %v", path, err)
	}
	return bytes.HasPrefix(opened, content)
}

// declaresEncrypted reports whether a config body has an encrypted destination.
func declaresEncrypted(body string) bool {
	return strings.Contains(body, `format = "encrypted"`)
}

// holdsTestKey reports whether the file at path is the test key.
func holdsTestKey(path string) bool {
	content, err := os.ReadFile(path)
	return err == nil && string(content) == testKeyText
}
