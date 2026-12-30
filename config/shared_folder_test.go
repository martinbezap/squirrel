package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func twoDestinations(first, second string) string {
	return fmt.Sprintf("[destinations.zeta]\n%s\n\n[destinations.alpha]\n%s\n", first, second)
}

func localDestination(root string, extra ...string) string {
	return fmt.Sprintf("type = \"local\"\nroot = %q\n%s", root, withFormat(extra))
}

func sftpDestination(host, user, root string, extra ...string) string {
	return fmt.Sprintf("type = \"sftp\"\nhost = %q\nuser = %q\nroot = %q\n%s",
		host, user, root, withFormat(extra))
}

// withFormat is a destination's further lines, with the mirror format where
// they name none.
func withFormat(lines []string) string {
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "format = ") {
		joined += "\n" + mirrorFormat
	}
	return joined
}

func kopiaDestination(root string) string {
	return fmt.Sprintf("type = \"kopia\"\nroot = %q\npassword = \"p\"", root)
}

func TestLoadExpandsHomeInARootOnThisMachine(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	destinations := map[string]struct{ body, want string }{
		"mirror":   {localDestination("~/backup"), filepath.Join(home, "backup")},
		"repo":     {kopiaDestination("~/repo"), filepath.Join(home, "repo")},
		"bare":     {kopiaDestination("~"), home},
		"relative": {localDestination("backup"), "backup"},
		"server":   {sftpDestination("store.example", "u", "~/backup"), "~/backup"},
	}
	var body strings.Builder
	for name, d := range destinations {
		fmt.Fprintf(&body, "[destinations.%s]\n%s\n", name, d.body)
	}
	cfg, err := Load(writeConfig(t, body.String()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for name, d := range destinations {
		if got := cfg.Destinations[name].Root; got != d.want {
			t.Errorf("destinations.%s root = %q, want %q", name, got, d.want)
		}
	}
}

func TestLoadRefusesTwoDestinationsWithOneFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	inHome := filepath.Join(home, "a")
	kopia := kopiaDestination("/srv/a")
	local := localDestination("/srv/a")
	remote := sftpDestination("store.example", "u", "/srv/a")
	for name, c := range map[string]struct{ first, second, folder string }{
		"same root":      {local, local, "/srv/a"},
		"trailing slash": {local, localDestination("/srv/a/"), "/srv/a"},
		"dot segment":    {local, localDestination("/srv/./a"), "/srv/a"},
		"mirror and encrypted": {local,
			localDestination("/srv/a", `format = "encrypted"`), "/srv/a"},
		"kopia":             {kopia, kopia, "/srv/a"},
		"home folder":       {localDestination("~/a"), localDestination(inHome), inHome},
		"kopia home folder": {kopiaDestination("~/a/"), kopiaDestination(inHome), inHome},
		"sftp":              {remote, remote, "/srv/a on u@store.example:22"},
		"sftp default port": {remote, sftpDestination("store.example", "u", "/srv/a", `port = "22"`), "/srv/a on u@store.example:22"},
		"sftp host case":    {remote, sftpDestination("Store.Example", "u", "/srv/a"), "/srv/a on u@store.example:22"},
		"sftp relative root": {sftpDestination("store.example", "u", "backup"),
			sftpDestination("store.example", "u", "./backup/", `format = "encrypted"`), "backup on u@store.example:22"},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, twoDestinations(c.first, c.second))
			want := "destinations.alpha and destinations.zeta share the folder " + c.folder + ","
			for range 8 {
				_, err := Load(path)
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "under a new name") {
					t.Fatalf("Load error = %v, want %q and the advice for a second copy", err, want)
				}
			}
		})
	}
}

func TestLoadAllowsDestinationsWithFoldersOfTheirOwn(t *testing.T) {
	local := localDestination("/srv/a")
	remote := sftpDestination("store.example", "u", "/srv/a")
	for name, c := range map[string]struct{ first, second string }{
		"another folder":       {local, localDestination("/srv/b")},
		"a folder inside":      {local, localDestination("/srv/a/inner")},
		"local and kopia":      {local, "type = \"kopia\"\nroot = \"/srv/a\"\npassword = \"p\""},
		"local and sftp":       {local, remote},
		"another host":         {remote, sftpDestination("other.example", "u", "/srv/a")},
		"another user":         {remote, sftpDestination("store.example", "v", "/srv/a")},
		"user in another case": {remote, sftpDestination("store.example", "U", "/srv/a")},
		"another port":         {remote, sftpDestination("store.example", "u", "/srv/a", `port = "23"`)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, twoDestinations(c.first, c.second))); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}
