package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/sync"
)

// encryptedMachine is one volume synced to an encrypted local destination.
type encryptedMachine struct {
	root, home, dest, cfgPath, keyPath string
}

func newEncryptedMachine(t *testing.T) encryptedMachine {
	t.Helper()
	root := t.TempDir()
	m := encryptedMachine{root: root, home: filepath.Join(root, "machine"), dest: filepath.Join(root, "dest")}
	docs := filepath.Join(m.home, "docs")
	for _, dir := range []string{docs, m.dest} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(docs, "a.txt"), "alpha")
	m.cfgPath = writeCheckConfig(t, "node_name = \"thisnode\"\ndb = "+strconv.Quote(filepath.Join(m.home, "index.db"))+
		"\n\n[destinations.backup]\ntype = \"local\"\nroot = "+strconv.Quote(m.dest)+"\nlayout = \"packed\"\nencrypted = true\n"+
		"\n[volumes.docs]\npath = "+strconv.Quote(docs)+"\nsync_to = [\"backup\"]\n")
	m.keyPath = filepath.Join(filepath.Dir(m.cfgPath), "key.txt")
	m.writeKey(t, m.addKey(t, nil))
	runCLI(t, "--config", m.cfgPath, "index", "docs")
	runCLI(t, "--config", m.cfgPath, "sync", "--init")
	return m
}

func (m encryptedMachine) addKey(t *testing.T, file []byte) []byte {
	t.Helper()
	grown, err := keys.AddKey(file, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return grown
}

func (m encryptedMachine) writeKey(t *testing.T, file []byte) {
	t.Helper()
	if err := os.WriteFile(m.keyPath, file, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWholeRestoreWithAnOlderKitSaysWhatStaysClosed(t *testing.T) {
	m := newEncryptedMachine(t)
	kit, err := os.ReadFile(m.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	m.writeKey(t, m.addKey(t, kit))
	writeTestFile(t, filepath.Join(m.home, "docs", "later.txt"), "written after the second key")
	runCLI(t, "--config", m.cfgPath, "index", "docs")
	runCLI(t, "--config", m.cfgPath, "sync")

	cfg, err := config.Load(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := sync.DiscoverIndexSnapshots(context.Background(), cfg.Destinations["backup"], []string{"docs"})
	if err != nil || len(snaps) != 2 {
		t.Fatalf("snapshots = %+v, %v; want two", snaps, err)
	}
	if err := os.RemoveAll(m.home); err != nil {
		t.Fatal(err)
	}
	m.writeKey(t, kit)

	out := runCLI(t, "--config", m.cfgPath, "--db", filepath.Join(m.root, "new", "index.db"),
		"restore", "--whole-computer", "--from", "backup", "--snapshot", snaps[1].Name, "--execute", "--yes")

	for _, want := range []string{"restore complete as far as the key file reaches", snaps[0].Name,
		"newer key stay closed", "Before you sync", "run the same command again"} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not say %q:\n%s", want, out)
		}
	}
}

func TestVerifyNamesTheFileUnderAnEncryptedRoot(t *testing.T) {
	m := newEncryptedMachine(t)
	var stored []string
	for _, dir := range []string{sync.ObjectsDirName, sync.PacksDirName} {
		err := filepath.WalkDir(filepath.Join(m.dest, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), "map-") {
				return err
			}
			rel, err := filepath.Rel(m.dest, path)
			if err != nil {
				return err
			}
			stored = append(stored, filepath.ToSlash(rel))
			return os.Remove(path)
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if len(stored) == 0 {
		t.Fatal("the destination holds no object or pack")
	}

	out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")

	for _, name := range stored {
		if !strings.Contains(out, "("+name+" under the root)") {
			t.Errorf("output does not name %s:\n%s", name, out)
		}
	}
}
