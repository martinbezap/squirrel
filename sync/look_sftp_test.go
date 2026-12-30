package sync

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/volmark"
)

var folderFiles = map[string]string{"a.txt": "alpha", "sub/b.txt": "bravo"}

// sftpMirrorOfPics is a pushed sftp mirror of a folder that has the volume's
// name, so that a root one level up mirrors into the folder itself.
func sftpMirrorOfPics(t *testing.T) (*mirrorFixture, *sftpTestServer) {
	t.Helper()
	f, srv := serverMirror(t, hashingServer)
	named := filepath.Join(filepath.Dir(f.src), "pics")
	if err := os.Rename(f.src, named); err != nil {
		t.Fatal(err)
	}
	f.src, f.pair.Volume.Path = named, named
	if err := volmark.Write(named, volmark.Marker{Volume: "pics"}); err != nil {
		t.Fatal(err)
	}
	f.pushFiles(t, folderFiles)
	return f, srv
}

// moveIntoSource moves the destination's root into the folder and points the
// destination at it there.
func (f *mirrorFixture) moveIntoSource(t *testing.T) {
	t.Helper()
	inside := filepath.Join(f.src, "backup")
	if err := os.Rename(f.dst, inside); err != nil {
		t.Fatal(err)
	}
	f.dst, f.pair.Destination.Root = inside, inside
}

func requireNoProbeFolders(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), volmark.ProbePrefix) {
			t.Errorf("%s was left behind", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// requireRefusedAsInside fails unless offload kept every file because the
// destination is the folder or lies inside it.
func requireRefusedAsInside(t *testing.T, rep offload.Report) {
	t.Helper()
	if rep.Offloaded != 0 || rep.NotDurable != len(folderFiles) {
		t.Fatalf("offload = %+v, want every file kept", rep)
	}
	for _, r := range rep.Results {
		if len(r.Failures) != 1 || !strings.Contains(r.Failures[0].Summary, "is the folder itself or lies inside it") {
			t.Errorf("%s: refusals = %+v, want the folder itself", r.Path, r.Failures)
		}
	}
}

func TestSFTPOffloadFreesFromAMirrorBesideTheFolder(t *testing.T) {
	f, _ := sftpMirrorOfPics(t)

	if rep := f.offloadGated(t); rep.Offloaded != len(folderFiles) {
		t.Fatalf("offload = %+v, want every file freed", rep)
	}
	requireNoProbeFolders(t, filepath.Dir(f.src))
}

func TestSFTPOffloadRefusesAMirrorThatIsTheFolder(t *testing.T) {
	cases := map[string]func(t *testing.T, f *mirrorFixture){
		"the root is the directory above the folder": func(_ *testing.T, f *mirrorFixture) {
			f.pair.Destination.Root = filepath.Dir(f.src)
		},
		"the root lies inside the folder": func(t *testing.T, f *mirrorFixture) { f.moveIntoSource(t) },
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := sftpMirrorOfPics(t)
			arrange(t, f)

			requireRefusedAsInside(t, f.offloadGated(t))

			if left := f.onSource(t, "a.txt", "sub/b.txt"); len(left) != len(folderFiles) {
				t.Fatalf("left on the source = %v, want both", left)
			}
			requireNoProbeFolders(t, filepath.Dir(f.src))
		})
	}
}

// TestSFTPOffloadFollowsASymlinkInTheRoot: the folder above a root that is a
// symlink is found by OpenSSH's real path. A server that leaves the symlink in
// its real path frees nothing.
func TestSFTPOffloadFollowsASymlinkInTheRoot(t *testing.T) {
	link := func(t *testing.T, f *mirrorFixture) {
		t.Helper()
		at := filepath.Join(filepath.Dir(f.src), "link")
		if err := os.Symlink(f.dst, at); err != nil {
			t.Fatal(err)
		}
		f.pair.Destination.Root = at
	}
	t.Run("into the folder", func(t *testing.T) {
		f, srv := sftpMirrorOfPics(t)
		srv.servesSFTPWithOpenSSH(t)
		f.moveIntoSource(t)
		link(t, f)

		requireRefusedAsInside(t, f.offloadGated(t))
	})
	t.Run("beside the folder", func(t *testing.T) {
		f, srv := sftpMirrorOfPics(t)
		srv.servesSFTPWithOpenSSH(t)
		link(t, f)

		if rep := f.offloadGated(t); rep.Offloaded != len(folderFiles) {
			t.Fatalf("offload = %+v, want every file freed", rep)
		}
	})
	t.Run("left unresolved by the server", func(t *testing.T) {
		f, _ := sftpMirrorOfPics(t)
		link(t, f)

		rep := f.offloadGated(t)

		if rep.Offloaded != 0 || !strings.Contains(rep.Results[0].Failures[0].Detail, "leaves the symlink") {
			t.Fatalf("offload = %+v, want every file kept over the symlink", rep)
		}
	})
}

// becomeLink replaces what the destination holds at name by a symlink to to.
func (f *mirrorFixture) becomeLink(t *testing.T, name, to string) {
	t.Helper()
	at := filepath.Join(f.dst, name)
	if err := os.RemoveAll(at); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(to, at); err != nil {
		t.Fatal(err)
	}
}

// TestSFTPOffloadKeepsWhatASymlinkBelowTheRootLeadsTo: below the root the
// search goes by names, so a directory there that is a symlink into the folder
// has to fail the look at the file before the search.
func TestSFTPOffloadKeepsWhatASymlinkBelowTheRootLeadsTo(t *testing.T) {
	cases := map[string]struct {
		link, to string
		kept     []string
	}{
		"the directory of the volume": {link: "pics", to: ".", kept: []string{"a.txt", "sub/b.txt"}},
		"a subfolder":                 {link: "pics/sub", to: "sub", kept: []string{"sub/b.txt"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := sftpMirrorOfPics(t)
			f.becomeLink(t, c.link, filepath.Join(f.src, c.to))

			rep := f.offloadGated(t)

			if left := f.onSource(t, "a.txt", "sub/b.txt"); !slices.Equal(left, c.kept) {
				t.Fatalf("offload = %+v, left on the source = %v, want %v", rep, left, c.kept)
			}
		})
	}
}

// TestSFTPOffloadKeepsObjectsBehindASymlinkIntoTheFolder is the same for the
// directory objects are stored in.
func TestSFTPOffloadKeepsObjectsBehindASymlinkIntoTheFolder(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	inside := filepath.Join(f.src, "stash")
	objects := filepath.Join(f.dst, ObjectsDirName)
	if err := os.Rename(objects, inside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, objects); err != nil {
		t.Fatal(err)
	}
	dests := declared(f.pair.Destination)

	rep, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{
		Name: "pics", Paths: []string{"."}, Require: []string{"vault"}, RequireDests: dests, Looks: looking(dests, f.src),
		KeyRefusal: everyKeyChecked,
	})

	if err != nil || rep.Offloaded != 0 || rep.NotDurable != 1 {
		t.Fatalf("offload = %+v, %v; want a.txt kept", rep, err)
	}
}

// TestSFTPOffloadNeedsTheProbeInTheTopOfTheFolder: a copy inside the folder is
// told by the probe folder in its top alone, so without one nothing is freed.
func TestSFTPOffloadNeedsTheProbeInTheTopOfTheFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to every directory")
	}
	f, _ := sftpMirrorOfPics(t)
	if err := os.Remove(f.source("a.txt")); err != nil {
		t.Fatal(err)
	}
	f.index(t)
	if err := os.Chmod(f.src, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.src, 0o755) })

	rep := f.offloadGated(t)

	if rep.Offloaded != 0 || len(f.onSource(t, "sub/b.txt")) != 1 {
		t.Fatalf("offload = %+v, want sub/b.txt kept", rep)
	}
	requireNoProbeFolders(t, f.src)
}

// unsearchable is a server that can't be asked about a directory above the root.
type unsearchable struct{ transport }

func (unsearchable) FindAbove(context.Context, string, string, map[string]bool) (bool, error) {
	return false, fs.ErrPermission
}

func TestSFTPLookFailsWhereItCannotSearch(t *testing.T) {
	f, _ := sftpMirrorOfPics(t)
	files := proofsAt(t, f.store, f.volumeID(t), "usb", "a.txt")
	l := lookThrough(t, f.pair.Destination, func(tr transport) transport { return unsearchable{tr} })

	unseen, err := l.look(context.Background(), "pics", volmark.ProbePrefix+"x", files)

	if !errors.Is(err, fs.ErrPermission) || unseen != nil {
		t.Errorf("look = %v, %v; want %v", unseen, err, fs.ErrPermission)
	}
}

// TestOffloadOfAnEncryptedDestinationInsideTheFolder: an encrypted root inside
// the folder is refused, and one above it frees, since objects and packs are
// files of their own outside the folder, as on a local disk.
func TestOffloadOfAnEncryptedDestinationInsideTheFolder(t *testing.T) {
	cases := map[string]struct {
		root  func(src string) string
		freed int
	}{
		"the root lies inside the folder":            {root: func(src string) string { return filepath.Join(src, "backup") }},
		"the root is the directory above the folder": {root: filepath.Dir, freed: len(folderFiles)},
	}
	for name, c := range cases {
		for _, backend := range contentBackends {
			t.Run(name+"/"+backend.name, func(t *testing.T) {
				f := setupNativeContentFixture(t, backend, "1B")
				named := filepath.Join(filepath.Dir(f.src), "pics")
				if err := os.Rename(f.src, named); err != nil {
					t.Fatal(err)
				}
				f.src, f.pair.Volume.Path = named, named
				if err := volmark.Write(named, volmark.Marker{Volume: "pics"}); err != nil {
					t.Fatal(err)
				}
				for rel, body := range folderFiles {
					f.write(t, rel, body)
				}
				f.index(t)
				f.mustPush(t)
				root := c.root(f.src)
				if err := os.CopyFS(root, os.DirFS(f.dst)); err != nil && !errors.Is(err, fs.ErrExist) {
					t.Fatal(err)
				}
				if err := os.RemoveAll(f.dst); err != nil {
					t.Fatal(err)
				}
				f.pair.Destination.Root = root
				dests := declared(f.pair.Destination)

				rep, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{
					Name: "pics", Paths: []string{"."}, Require: []string{"vault"}, RequireDests: dests, Looks: looking(dests, f.src),
					KeyRefusal: everyKeyChecked,
				})

				if err != nil || rep.Offloaded != c.freed {
					t.Fatalf("offload = %+v, %v; want %d freed", rep, err, c.freed)
				}
				if c.freed == 0 {
					requireRefusedAsInside(t, rep)
				}
				requireNoProbeFolders(t, filepath.Dir(f.src))
			})
		}
	}
}
