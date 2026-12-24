package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/volmark"
)

const ageHeader = "age-encryption.org/v1\n"

// encrypt turns the fixture's destination into an encrypted one over an empty
// root, with a throwaway key file of one key.
func (f *nativeContentFixture) encrypt(t *testing.T) *nativeContentFixture {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(f.dst, "pics")); err != nil {
		t.Fatal(err)
	}
	_, content := testKeyFile(t, 1)
	f.pair.Destination.Encrypted = true
	f.pair.Destination.KeyFile = filepath.Join(t.TempDir(), "key.txt")
	f.useKeyFile(t, content)
	return f
}

func (f *nativeContentFixture) useKeyFile(t *testing.T, content []byte) {
	t.Helper()
	if err := os.WriteFile(f.pair.Destination.KeyFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *nativeContentFixture) keyFile(t *testing.T) (*keys.File, []byte) {
	t.Helper()
	content, err := os.ReadFile(f.pair.Destination.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	k, err := keys.Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	return k, content
}

func (f *nativeContentFixture) names(t *testing.T) namer {
	t.Helper()
	k, _ := f.keyFile(t)
	naming := k.NamingKey()
	return namer{key: &naming}
}

// gate runs the marker gate of one push of volume.
func (f *nativeContentFixture) gate(t *testing.T, volume string, init bool) error {
	t.Helper()
	h := newDestinationRoot(f.store, f.pair.Destination, volume)
	defer h.close()
	return h.ensureMarker(context.Background(), init)
}

func (f *nativeContentFixture) openForReading(volumes ...string) error {
	tr, _, err := openReadOnly(context.Background(), f.pair.Destination, volumes...)
	if err != nil {
		return err
	}
	return tr.Close()
}

// rootFiles are the files on the destination, as sorted slash paths.
func (f *nativeContentFixture) rootFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(f.dst, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(f.dst, p)
		files = append(files, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

func (f *nativeContentFixture) rootMarkerFile() string {
	return filepath.Join(f.dst, rootMarkerName)
}

func encryptedFixtures(t *testing.T, run func(t *testing.T, f *nativeContentFixture)) {
	t.Helper()
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			run(t, setupNativeContentFixture(t, b, "1B").encrypt(t))
		})
	}
}

func requireRefusal(t *testing.T, err error, wants ...string) {
	t.Helper()
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to say %q", err, want)
		}
	}
}

func TestInitWritesEncryptedMarkers(t *testing.T) {
	encryptedFixtures(t, func(t *testing.T, f *nativeContentFixture) {
		requireRefusal(t, f.gate(t, "pics", false), "--init")
		if files := f.rootFiles(t); len(files) != 0 {
			t.Fatalf("a refused push wrote %v", files)
		}
		if err := f.gate(t, "pics", true); err != nil {
			t.Fatal(err)
		}
		dir := f.names(t).volumeDir("pics")
		want := []string{rootMarkerName, dir + "/" + volmark.MarkerName}
		slices.Sort(want)
		if files := f.rootFiles(t); !slices.Equal(files, want) {
			t.Fatalf("root holds %v, want %v", files, want)
		}
		for _, name := range want {
			stored, err := os.ReadFile(filepath.Join(f.dst, name))
			if err != nil || !bytes.HasPrefix(stored, []byte(ageHeader)) {
				t.Fatalf("%s is not an age file: %v", name, err)
			}
		}
		if err := f.gate(t, "pics", false); err != nil {
			t.Fatalf("a push after --init: %v", err)
		}
		if err := f.openForReading("pics"); err != nil {
			t.Fatal(err)
		}
	})
}

// An added key leaves the names, so the root stays the key file's.
func TestAnAddedKeyKeepsTheRoot(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B").encrypt(t)
	if err := f.gate(t, "pics", true); err != nil {
		t.Fatal(err)
	}
	_, content := f.keyFile(t)
	grown, err := keys.AddKey(content, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.useKeyFile(t, grown)
	if err := f.gate(t, "pics", false); err != nil {
		t.Fatal(err)
	}
}

func TestAWrongKeyFileIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	encryptedFixtures(t, func(t *testing.T, f *nativeContentFixture) {
		if err := f.gate(t, "pics", true); err != nil {
			t.Fatal(err)
		}
		held := f.rootFiles(t)
		_, right := f.keyFile(t)
		_, wrong := testKeyFile(t, 1)
		_, own, _ := strings.Cut(string(right), "\n")
		for name, tc := range map[string]struct {
			content []byte
			want    string
		}{
			"another key file":         {wrong, "no key in"},
			"another first key":        {slices.Concat(wrong, []byte(own)), "the first key"},
			"no key file":              {nil, "save your recovery kit"},
			"a file that holds no key": {[]byte("# nothing\n"), "no key in it"},
		} {
			if tc.content == nil {
				if err := os.Remove(f.pair.Destination.KeyFile); err != nil {
					t.Fatal(err)
				}
			} else {
				f.useKeyFile(t, tc.content)
			}
			for _, init := range []bool{false, true} {
				requireRefusal(t, f.gate(t, "pics", init), tc.want)
			}
			if err := f.openForReading("pics"); err == nil {
				t.Errorf("%s: the root opened for reading", name)
			}
			if files := f.rootFiles(t); !slices.Equal(files, held) {
				t.Errorf("%s: root holds %v, want %v", name, files, held)
			}
		}
	})
}

// The first key names every file: a key file that has it elsewhere is told to
// move it up, and one that lost it to be put back.
func TestAnotherFirstKeyIsToldWhatToPutRight(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B").encrypt(t)
	k, first := f.keyFile(t)
	both, err := keys.AddKey(first, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.useKeyFile(t, both)
	if err := f.gate(t, "pics", true); err != nil {
		t.Fatal(err)
	}
	second := both[len(first):]
	_, other := testKeyFile(t, 1)

	f.useKeyFile(t, slices.Concat(second, first))
	line := fmt.Sprintf("the key on line %d of it did", bytes.Count(slices.Concat(second, first), []byte("\n")))
	requireRefusal(t, f.gate(t, "pics", false), line, k.Fingerprints()[0], "move that line above the other keys")
	f.useKeyFile(t, slices.Concat(other, second))
	requireRefusal(t, f.gate(t, "pics", false), "no other key in it did", "put the key file of this root back")
}

// A root marker that does not open, or can't be read, stops a push and
// leaves the root readable to a key file that opens a volume's marker.
func TestADamagedRootMarkerStillLetsTheRootBeRead(t *testing.T) {
	spoil := map[string]struct {
		do   func(t *testing.T, path string)
		says string
	}{
		"a flipped byte": {func(t *testing.T, path string) {
			marker := readArtifact(t, path)
			marker[len(marker)-1] ^= 1
			writeSpoiled(t, path, marker)
		}, "damaged"},
		"oversized": {func(t *testing.T, path string) {
			writeSpoiled(t, path, make([]byte, maxMarkerBytes+1))
		}, "could not be read"},
		"unreadable": {func(t *testing.T, path string) { unreadable(t, path) }, "could not be read"},
		"a directory": {func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
		}, "could not be read"},
	}
	for name, tc := range spoil {
		t.Run(name, func(t *testing.T) {
			encryptedFixtures(t, func(t *testing.T, f *nativeContentFixture) {
				if err := f.gate(t, "pics", true); err != nil {
					t.Fatal(err)
				}
				tc.do(t, f.rootMarkerFile())
				for _, init := range []bool{false, true} {
					requireErrorSaying(t, f.gate(t, "pics", init), tc.says, "move")
				}
				if err := f.openForReading("other", "pics"); err != nil {
					t.Fatalf("a volume marker that opens proves the key file: %v", err)
				}
				requireErrorSaying(t, f.openForReading("other"), tc.says, "No volume marker opens either", "run this again")

				if err := os.Rename(f.rootMarkerFile(), filepath.Join(t.TempDir(), "kept")); err != nil {
					t.Fatalf("move the marker away: %v", err)
				}
				if err := f.gate(t, "pics", true); err != nil {
					t.Fatalf("--init with the spoiled marker moved away: %v", err)
				}
			})
		})
	}
}

// A damaged volume marker is left alone, and a push and a check of the
// markers both say how to have it written again.
func TestADamagedVolumeMarkerNamesTheWayOut(t *testing.T) {
	encryptedFixtures(t, func(t *testing.T, f *nativeContentFixture) {
		if err := f.gate(t, "pics", true); err != nil {
			t.Fatal(err)
		}
		marker := f.atDestination(f.names(t).volumeDir("pics"), volmark.MarkerName)
		writeSpoiled(t, marker, []byte("damaged"))
		for _, init := range []bool{false, true} {
			requireErrorSaying(t, f.gate(t, "pics", init), damagedMarkerAdvice)
		}
		tr, names, err := openReadOnly(context.Background(), f.pair.Destination, "pics")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tr.Close() }()
		requireErrorSaying(t, requireVolumeMarkers(context.Background(), tr, f.pair.Destination, names, []string{"pics"}), damagedMarkerAdvice)

		if err := os.Rename(marker, filepath.Join(t.TempDir(), "kept")); err != nil {
			t.Fatal(err)
		}
		if err := f.gate(t, "pics", true); err != nil {
			t.Fatalf("--init with the damaged marker moved away: %v", err)
		}
	})
}

func writeSpoiled(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func requireErrorSaying(t *testing.T, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to say %q", err, want)
		}
	}
}

func TestALostRootMarker(t *testing.T) {
	encryptedFixtures(t, func(t *testing.T, f *nativeContentFixture) {
		if err := f.gate(t, "pics", true); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f.rootMarkerFile()); err != nil {
			t.Fatal(err)
		}
		held := f.rootFiles(t)
		requireRefusal(t, f.gate(t, "pics", false), "with --init")
		requireRefusal(t, f.gate(t, "other", true), "volume that is there")
		if files := f.rootFiles(t); !slices.Equal(files, held) {
			t.Fatalf("refused pushes left %v, want %v", files, held)
		}
		if err := f.openForReading("pics"); err != nil {
			t.Fatalf("a restore without the marker: %v", err)
		}
		if err := f.gate(t, "pics", true); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(f.rootMarkerFile()); err != nil {
			t.Fatalf("--init did not write the marker back: %v", err)
		}
	})
}

// An --init that died after staging the root marker is retried.
func TestInitTakesARootThatHoldsOnlyStaging(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B").encrypt(t)
	staged := filepath.Join(f.dst, filepath.FromSlash(rootMarkerStagingName(f.names(t).volumeDir("pics"))))
	if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("half a marker"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.gate(t, "pics", true); err != nil {
		t.Fatal(err)
	}
}

// Two --init pushes can meet: the second finds the marker and checks it.
func TestASecondRootMarkerIsCheckedNotWritten(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B").encrypt(t)
	if err := f.gate(t, "pics", true); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(f.rootMarkerFile())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	write := func() error {
		h := newDestinationRoot(f.store, f.pair.Destination, "pics")
		defer h.close()
		tr, err := h.guarded(ctx, nameGuard{bootstrap: true})
		if err != nil {
			t.Fatal(err)
		}
		h.marked = false
		_, content := testKeyFile(t, 1)
		if h.keys, err = keys.Parse(content); err != nil {
			t.Fatal(err)
		}
		return h.writeRootMarker(ctx, tr)
	}
	requireRefusal(t, write())
	if now, err := os.ReadFile(f.rootMarkerFile()); err != nil || !bytes.Equal(now, first) {
		t.Fatalf("the first marker changed: %v", err)
	}
}

// A config that lost `encrypted = true` must not start a plain tree beside
// the encrypted one, on either layout.
func TestAPlainDestinationRefusesAnEncryptedRoot(t *testing.T) {
	encryptedFixtures(t, func(t *testing.T, f *nativeContentFixture) {
		if err := f.gate(t, "pics", true); err != nil {
			t.Fatal(err)
		}
		held := f.rootFiles(t)
		f.pair.Destination.Encrypted = false
		for _, layout := range []string{"packed", "mirror"} {
			f.pair.Destination.Layout = layout
			requireRefusal(t, f.gate(t, "pics", true), "encrypted = true")
			requireRefusal(t, f.openForReading("pics"), "encrypted = true")
		}
		if files := f.rootFiles(t); !slices.Equal(files, held) {
			t.Fatalf("root holds %v, want %v", files, held)
		}
	})
}

func TestAnEncryptedDestinationRefusesAPlainRoot(t *testing.T) {
	encryptedFixtures(t, func(t *testing.T, f *nativeContentFixture) {
		plain := filepath.Join(f.dst, "pics")
		if err := os.MkdirAll(plain, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := volmark.Write(plain, volmark.Marker{Volume: "pics"}); err != nil {
			t.Fatal(err)
		}
		held := f.rootFiles(t)
		requireRefusal(t, f.gate(t, "pics", false), "pics/"+volmark.MarkerName)
		requireRefusal(t, f.gate(t, "pics", true), "use a new folder as the root")
		if files := f.rootFiles(t); !slices.Equal(files, held) {
			t.Fatalf("root holds %v, want %v", files, held)
		}
	})
}

// A listing that fails is reported as itself, never as an empty root.
func TestAFailedListingIsNoEmptyRoot(t *testing.T) {
	for name, failing := range map[string]int{"the root": 1, "a folder below it": 2} {
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, "1B").encrypt(t)
			writeSpoiled(t, f.atDestination("plain.txt"), []byte("plain"))
			if failing == 2 {
				if err := os.Mkdir(f.atDestination("folder"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(f.atDestination("plain.txt"), f.atDestination("folder", "plain.txt")); err != nil {
					t.Fatal(err)
				}
			}
			h := newDestinationRoot(f.store, f.pair.Destination, "pics")
			defer h.close()
			h.openTransport = failingListing(failing)
			held := f.rootFiles(t)
			if err := h.ensureMarker(context.Background(), true); !errors.Is(err, errRefusedCall) {
				t.Fatalf("err = %v, want the failed listing", err)
			}
			if files := f.rootFiles(t); !slices.Equal(files, held) {
				t.Fatalf("root holds %v, want %v", files, held)
			}
		})
	}
}

// failingListing opens a destination whose nth listing fails, and no other
// call.
func failingListing(n int) func(context.Context, *config.Destination) (transport, error) {
	return func(ctx context.Context, dest *config.Destination) (transport, error) {
		raw, err := openDestinationTransport(ctx, dest)
		if err != nil {
			return nil, err
		}
		listings := 0
		return refusingTransport{transport: raw, refuse: func(op, _ string) bool {
			if op == "list" {
				listings++
			}
			return op == "list" && listings == n
		}}, nil
	}
}

func TestMarkersLeaveARootEmpty(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{rootMarkerName, "pics/" + volmark.MarkerName} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tr, err := openLocalTransport(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	if empty, err := treeEmpty(context.Background(), tr, "."); err != nil || !empty {
		t.Fatalf("treeEmpty = %v, %v; want the markers to leave the root empty", empty, err)
	}
	if empty, err := treeEmpty(context.Background(), tr, "pics"); err != nil || !empty {
		t.Fatalf("treeEmpty(pics) = %v, %v", empty, err)
	}
}

// A clear destination given `encrypted = true` under the same name ends in
// refusals that all say to declare a new destination instead.
func TestEncryptingADestinationInPlaceNamesANewOne(t *testing.T) {
	for _, newRoot := range []bool{false, true} {
		t.Run(fmt.Sprintf("new root %t", newRoot), func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, "8B")
			f.write(t, "a.txt", "a file above the threshold")
			f.index(t)
			f.mustPush(t)
			dst := f.dst
			f.encrypt(t)
			if newRoot {
				f.dst = t.TempDir()
				f.pair.Destination.Root = f.dst
			} else if err := os.MkdirAll(filepath.Join(dst, "pics"), 0o755); err != nil {
				t.Fatal(err)
			} else {
				writeSpoiled(t, filepath.Join(dst, "pics", "clear.txt"), []byte("clear"))
			}
			for _, init := range []bool{false, true} {
				_, err := f.push(t, Options{Init: init})
				requireRefusal(t, err, "a new destination under a new name", "before you remove the old one")
			}
		})
	}
}
