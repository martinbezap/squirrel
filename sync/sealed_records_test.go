package sync

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

func (f *nativeContentFixture) recordedUploads(t *testing.T) []store.RecordedUpload {
	t.Helper()
	vol, err := f.store.GetVolumeByName(context.Background(), "pics")
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := f.store.ListRecordedUploads(context.Background(), vol.ID, "vault")
	if err != nil {
		t.Fatal(err)
	}
	return recorded
}

func wantSize(t *testing.T, path string, want int64) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != want {
		t.Errorf("%s holds %d bytes, computed %d", filepath.Base(path), info.Size(), want)
	}
}

// TestSealedSizeIsTheSizeAPushStores holds sealedSize to the files pushes
// write: objects from empty to past a megabyte, on both sides of the chunk
// boundaries, and packs, before the key file gets a second key and after.
func TestSealedSizeIsTheSizeAPushStores(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MB").emptyRoot(t)
	objectSizes := []int{0, 1, 500, 65535, 65536, 65537, 131072, 1<<20 + 1}
	var objects []string
	writeAndPush := func(label string, packThreshold int64, sizes []int, opts Options) {
		f.pair.Destination.PackThreshold = packThreshold
		for _, size := range sizes {
			body := string(testContent(size))
			if size > 0 {
				body = label[:1] + body[1:]
			}
			if packThreshold == 0 {
				objects = append(objects, body)
			}
			f.write(t, label+"-"+strconv.Itoa(size), body)
		}
		f.index(t)
		if rep, err := f.push(t, opts); err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push of %s: status=%q err=%v", label, rep.Status, err)
		}
	}
	writeAndPush("objects", 0, objectSizes, Options{Init: true})
	writeAndPush("packed", 1<<30, []int{3, 700, 200_000}, Options{})

	_, content := f.keyFile(t)
	grown, err := keys.AddKey(content, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.useKeyFile(t, grown)
	writeAndPush("later objects", 0, []int{2, 66000}, Options{})
	writeAndPush("after the key", 1<<30, []int{5, 900}, Options{})

	for _, body := range objects {
		wantSize(t, f.sealedObjectPath(t, body), sealedSize(paddedSize(int64(len(body)))))
	}
	var packs int
	for _, r := range f.recordedUploads(t) {
		if r.PackID == 0 {
			continue
		}
		packs++
		wantSize(t, f.atDestination(filepath.FromSlash(packName(f.names(t), r.Key))), sealedSize(r.Size))
	}
	if packs == 0 {
		t.Fatal("no content was packed")
	}
	f.mustPush(t)
}

// An empty file sealed with no padding is the smallest file an encrypted
// destination can hold.
func TestSealedSizeOfAnySize(t *testing.T) {
	k, _ := testKeyFile(t, 2)
	for _, size := range []int{0, 1, 65535, 65536, 65537, 196608, 196609} {
		if got := int64(len(sealBytes(t, k, testContent(size)))); got != sealedSize(int64(size)) {
			t.Errorf("%d bytes seal to %d, computed %d", size, got, sealedSize(int64(size)))
		}
	}
}

// wantLeftAlone checks that a push failed on a file it found and did not
// replace.
func wantLeftAlone(t *testing.T, rep Report, err error) {
	t.Helper()
	left := func(f FailedFile) bool { return strings.Contains(f.Message, "squirrel never replaces it") }
	if err == nil || !slices.ContainsFunc(rep.Transfer.FailedFiles, left) {
		t.Fatalf("push: status=%q err=%v failed=%v, want the file left alone", rep.Status, err, rep.Transfer.FailedFiles)
	}
}

// rootDamage is one way an encrypted root comes to lack what squirrel
// records there, and how many of the fixture's files it takes.
type rootDamage struct {
	name  string
	files int
	do    func(t *testing.T, f *nativeContentFixture) (path string)
}

func (f *nativeContentFixture) onlyPackPath(t *testing.T) string {
	t.Helper()
	pack, _ := f.onlyPack(t)
	return f.atDestination(filepath.FromSlash(packName(f.names(t), pack.PackKey)))
}

func removeStored(t *testing.T, path string) string {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	return path
}

var encryptedRootDamages = []rootDamage{
	{"deleted object", 1, func(t *testing.T, f *nativeContentFixture) string {
		return removeStored(t, f.sealedObjectPath(t, lone))
	}},
	{"deleted pack", 2, func(t *testing.T, f *nativeContentFixture) string {
		return removeStored(t, f.onlyPackPath(t))
	}},
	{"truncated object", 1, func(t *testing.T, f *nativeContentFixture) string {
		path := f.sealedObjectPath(t, lone)
		cutStored(t, path, 1)
		return path
	}},
}

// A push to an encrypted root refuses once a recorded object or pack is
// gone or cut short, and a reset and a push with --init bring every file
// back. A file at the wrong size is moved away first, as squirrel never
// replaces one.
func TestEncryptedPushRefusesARootThatLacksItsUploads(t *testing.T) {
	for _, damage := range encryptedRootDamages {
		t.Run(damage.name, func(t *testing.T) {
			encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
				f.mustInit(t)
				f.mustPush(t)
				path := damage.do(t, f)
				before := filesUnder(t, f.dst)

				rep, refusal := f.push(t, Options{})
				if !errors.Is(refusal, ErrRefused) || !strings.Contains(refusal.Error(), "lacks "+strconv.Itoa(damage.files)+" file(s)") {
					t.Fatalf("push: status=%q err=%v, want a refusal of %d file(s)", rep.Status, refusal, damage.files)
				}
				if after := filesUnder(t, f.dst); !slices.Equal(after, before) {
					t.Fatalf("the refused push left %v, was %v", after, before)
				}
				if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
					t.Fatal(err)
				}
				if _, statErr := os.Stat(path); statErr == nil {
					if !strings.Contains(refusal.Error(), filepath.Base(path)) {
						t.Fatalf("refusal = %v, want it to name %s", refusal, filepath.Base(path))
					}
					rep, err := f.push(t, Options{Init: true})
					wantLeftAlone(t, rep, err)
					if err := os.Rename(path, filepath.Join(t.TempDir(), "kept")); err != nil {
						t.Fatal(err)
					}
				}
				f.mustInit(t)
				f.mustPush(t)
				wantRestored(t, f.restoreAll(t), allEncryptedContent())
			})
		})
	}
}

// sealToBoth replaces the file at path with content encrypted to the keys of
// both files, as age writes it for two recipients.
func sealToBoth(t *testing.T, path string, content []byte, first, second *keys.File) {
	t.Helper()
	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, first.Recipient(), second.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, sealed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A file at an object's name that holds the content in another size than
// squirrel writes is left alone, so that no record names it.
func TestEncryptedAdoptionKeepsToTheSizeSquirrelWrites(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B").emptyRoot(t)
	f.write(t, "lone.txt", lone)
	f.index(t)
	f.mustInit(t)
	if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
		t.Fatal(err)
	}
	k, content := f.keyFile(t)
	other, _ := testKeyFile(t, 1)
	path := f.sealedObjectPath(t, lone)
	sealToBoth(t, path, padded(lone), k, other)
	f.useKeyFile(t, content)
	rep, err := f.push(t, Options{Init: true})
	wantLeftAlone(t, rep, err)
	if recorded := f.recordedUploads(t); len(recorded) != 0 {
		t.Fatalf("recorded %v", recorded)
	}
}
