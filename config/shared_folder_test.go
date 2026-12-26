package config

import (
	"fmt"
	"strings"
	"testing"
)

func twoDestinations(first, second string) string {
	return fmt.Sprintf("[destinations.zeta]\n%s\n\n[destinations.alpha]\n%s\n", first, second)
}

func localDestination(root string, extra ...string) string {
	return fmt.Sprintf("type = \"local\"\nroot = %q\n%s", root, strings.Join(extra, "\n"))
}

func sftpDestination(host, user, root string, extra ...string) string {
	return fmt.Sprintf("type = \"sftp\"\nhost = %q\nuser = %q\nroot = %q\nencrypted = false\n%s",
		host, user, root, strings.Join(extra, "\n"))
}

func TestLoadRefusesTwoDestinationsWithOneFolder(t *testing.T) {
	const kopia = "type = \"kopia\"\nroot = \"/srv/a\"\npassword = \"p\""
	local := localDestination("/srv/a")
	remote := sftpDestination("store.example", "u", "/srv/a")
	for name, c := range map[string]struct{ first, second, folder string }{
		"same root":         {local, local, "/srv/a"},
		"trailing slash":    {local, localDestination("/srv/a/"), "/srv/a"},
		"dot segment":       {local, localDestination("/srv/./a"), "/srv/a"},
		"mirror and packed": {local, localDestination("/srv/a", `layout = "packed"`), "/srv/a"},
		"plain and encrypted": {local,
			localDestination("/srv/a", `layout = "packed"`, "encrypted = true"), "/srv/a"},
		"kopia":             {kopia, kopia, "/srv/a"},
		"sftp":              {remote, remote, "/srv/a on u@store.example:22"},
		"sftp default port": {remote, sftpDestination("store.example", "u", "/srv/a", `port = "22"`), "/srv/a on u@store.example:22"},
		"sftp host case":    {remote, sftpDestination("Store.Example", "u", "/srv/a"), "/srv/a on u@store.example:22"},
		"sftp relative root": {sftpDestination("store.example", "u", "backup"),
			sftpDestination("store.example", "u", "./backup/", `layout = "packed"`), "backup on u@store.example:22"},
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
