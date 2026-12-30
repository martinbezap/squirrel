package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

// lone and shared are one content per artifact kind under encryptedContent's
// threshold: an object of its own, and two members of a pack.
const encryptedThreshold = "64B"

var (
	lone   = strings.Repeat("an object of its own\n", 20)
	shared = []string{"first member of a pack", "second member of a pack"}
)

func writeEncryptedContent(t *testing.T, f *nativeContentFixture) {
	t.Helper()
	f.write(t, "lone.txt", lone)
	f.write(t, "a.txt", shared[0])
	f.write(t, "b.txt", shared[1])
	f.index(t)
}

// encryptedContent runs run over an encrypted destination of both backends,
// with the content written and indexed.
func encryptedContent(t *testing.T, run func(t *testing.T, b contentBackend, f *nativeContentFixture)) {
	t.Helper()
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, encryptedThreshold).emptyRoot(t)
			writeEncryptedContent(t, f)
			run(t, b, f)
		})
	}
}

func (f *nativeContentFixture) mustInit(t *testing.T) {
	t.Helper()
	rep, err := f.push(t, Options{Init: true})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("push --init: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}
}

func (f *nativeContentFixture) sealedObjectPath(t *testing.T, body string) string {
	t.Helper()
	name := objectName(f.names(t), mustHex(t, blake3Hex(body)))
	return filepath.Join(f.dst, filepath.FromSlash(name))
}

// decrypted is what the stored file at path holds.
func (f *nativeContentFixture) decrypted(t *testing.T, path string) []byte {
	t.Helper()
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := f.keyFile(t)
	content, err := unsealBytes(k.Identities(), stored)
	if err != nil {
		t.Fatalf("decrypt %s: %v", path, err)
	}
	return content
}

// sealedFor is content as someone holding the public key would store it.
func (f *nativeContentFixture) sealedFor(t *testing.T, content []byte) []byte {
	t.Helper()
	k, _ := f.keyFile(t)
	return sealBytes(t, k, content)
}

func padded(body string) []byte {
	return append([]byte(body), make([]byte, paddedSize(int64(len(body)))-int64(len(body)))...)
}

func (f *nativeContentFixture) onlyPack(t *testing.T) (store.Pack, store.RemotePack) {
	t.Helper()
	records, err := f.store.ListRemotePacks(context.Background(), "vault")
	if err != nil || len(records) != 1 {
		t.Fatalf("ListRemotePacks = %d records, %v; want one", len(records), err)
	}
	pack, err := f.store.GetPack(context.Background(), records[0].PackID)
	if err != nil {
		t.Fatal(err)
	}
	return pack, records[0].RemotePack
}

// storedProof is the fingerprint and stored size a landing records for the
// file at path.
func storedProof(t *testing.T, b contentBackend, path string) (algo, value string, size int64) {
	t.Helper()
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	algo, value = wantFingerprint(b, string(stored))
	return algo, value, int64(len(stored))
}

func TestEncryptedPushRecordsTheStoredBytes(t *testing.T) {
	encryptedContent(t, func(t *testing.T, b contentBackend, f *nativeContentFixture) {
		f.mustInit(t)

		path := f.sealedObjectPath(t, lone)
		if got := f.decrypted(t, path); !bytes.Equal(got, padded(lone)) {
			t.Fatalf("object holds %d bytes, want the content padded to %d", len(got), len(padded(lone)))
		}
		obj, ok := f.remoteObject(t, lone)
		algo, value, _ := storedProof(t, b, path)
		if !ok || obj.ChecksumAlgo.String != algo || obj.Checksum.String != value {
			t.Fatalf("object record = %+v, want %s %s", obj, algo, value)
		}

		pack, rec := f.onlyPack(t)
		name := packName(f.names(t), pack.PackKey)
		if held := f.decrypted(t, f.atDestination(filepath.FromSlash(name))); int64(len(held)) != pack.SizeBytes {
			t.Fatalf("pack holds %d bytes, want its %d with no padding", len(held), pack.SizeBytes)
		}
		algo, value, size := storedProof(t, b, f.atDestination(filepath.FromSlash(name)))
		if pack.SizeBytes >= size || rec.ChecksumAlgo.String != algo || rec.Checksum.String != value {
			t.Fatalf("pack record = %+v %+v, want %s %s over %d stored bytes", pack, rec, algo, value, size)
		}
		for _, file := range f.rootFiles(t) {
			held := f.decrypted(t, filepath.Join(f.dst, file))
			if strings.Contains(file, blake3Hex(lone)) || len(held) == 0 {
				t.Errorf("%s: holds %d bytes", file, len(held))
			}
		}
		f.mustPush(t)
	})
}

// The first push is the one that writes the markers: one that dies at any of
// its transport calls, or loses power there, is finished by the next --init.
func TestEncryptedFirstPushCrashAtEveryCall(t *testing.T) {
	for _, b := range contentBackends {
		setup := func(t *testing.T) *nativeContentFixture {
			f := setupNativeContentFixture(t, b, encryptedThreshold).emptyRoot(t)
			writeEncryptedContent(t, f)
			f.oneAtATime()
			return f
		}
		t.Run(b.name, func(t *testing.T) {
			for i, c := range recordFirstPushCalls(t, setup(t)) {
				for _, mode := range crashModesFor(c) {
					t.Run(fmt.Sprintf("%03d-%s-%s", i, c.op, crashModeNames[mode]), func(t *testing.T) {
						t.Parallel()
						runFirstPushCrash(t, setup(t), &faultTransport{crashAt: crashAtCall(i), mode: mode})
					})
				}
				for _, cut := range powerCuts {
					t.Run(fmt.Sprintf("%03d-%s-cut-%s", i, c.op, cut.name), func(t *testing.T) {
						t.Parallel()
						runFirstPushCrash(t, setup(t), &faultTransport{crashAt: crashAtCall(i), mode: cut.mode, powerCut: true, keep: cut.keep})
					})
				}
			}
		})
	}
}

func recordFirstPushCalls(t *testing.T, f *nativeContentFixture) []transportCall {
	t.Helper()
	var calls []transportCall
	rep, err := f.pushViaWith(t, Options{Init: true}, func(tr transport) transport {
		return &faultTransport{transport: tr, mode: crashBefore, crashAt: func(c transportCall) bool {
			calls = append(calls, c)
			return false
		}}
	})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("recording push: status=%q err=%v", rep.Status, err)
	}
	return calls
}

func runFirstPushCrash(t *testing.T, f *nativeContentFixture, fault *faultTransport) {
	t.Helper()
	rep, err := f.pushViaWith(t, Options{Init: true}, func(tr transport) transport {
		fault.transport = tr
		return fault
	})
	if !crashedOn(rep, err) {
		t.Fatalf("crashing push: status=%q err=%v, want the injected crash", rep.Status, err)
	}
	f.mustInit(t)
	f.checkArtifactsVouch(t)
	wantRestored(t, f.restoreAll(t), allEncryptedContent())
}

// A file at an artifact's name is confirmed by what it decrypts to, and
// nothing is sent beside it.
func TestEncryptedPushAdoptsItsOwnOrphan(t *testing.T) {
	encryptedContent(t, func(t *testing.T, b contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
			t.Fatal(err)
		}
		path := f.sealedObjectPath(t, lone)
		orphan, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if b.name == sftpContent.name {
			rep, err := f.pushVia(t, func(tr transport) transport { return lyingHashTransport{tr} })
			if _, ok := f.remoteObject(t, lone); ok || err == nil {
				t.Fatalf("push over a server hash that differs: status=%q err=%v, recorded=%t", rep.Status, err, ok)
			}
		}
		var sent []string
		rep, err := f.pushVia(t, func(tr transport) transport {
			return refusingTransport{transport: tr, refuse: func(op, name string) bool {
				if op == "put" {
					sent = append(sent, name)
				}
				return false
			}}
		})
		if err != nil || rep.Status != store.RunStatusSuccess {
			t.Fatalf("push: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
		}
		for _, name := range sent {
			if strings.HasSuffix(name, stagingKey(objectName(f.names(t), mustHex(t, blake3Hex(lone))))) {
				t.Errorf("sent %s beside the object at its name", name)
			}
		}
		now, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(now, orphan) {
			t.Fatalf("the object was replaced: %v", err)
		}
		obj, ok := f.remoteObject(t, lone)
		algo, value, _ := storedProof(t, b, path)
		if !ok || obj.ChecksumAlgo.String != algo || obj.Checksum.String != value {
			t.Fatalf("object record = %+v, want %s %s", obj, algo, value)
		}
	})
}

func TestEncryptedPushNeverReplacesAForeignFile(t *testing.T) {
	foreign := map[string]func(t *testing.T, f *nativeContentFixture) []byte{
		"other content": func(t *testing.T, f *nativeContentFixture) []byte {
			return f.sealedFor(t, padded(strings.ToUpper(lone)))
		},
		"unpadded": func(t *testing.T, f *nativeContentFixture) []byte { return f.sealedFor(t, []byte(lone)) },
		"clear":    func(*testing.T, *nativeContentFixture) []byte { return []byte(lone) },
		"cut": func(t *testing.T, f *nativeContentFixture) []byte {
			sealed := f.sealedFor(t, padded(lone))
			return sealed[:len(sealed)-1]
		},
		"another key": func(t *testing.T, _ *nativeContentFixture) []byte {
			k, _ := testKeyFile(t, 1)
			return sealBytes(t, k, padded(lone))
		},
	}
	for name, file := range foreign {
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, encryptedThreshold).emptyRoot(t)
			writeEncryptedContent(t, f)
			path := f.sealedObjectPath(t, lone)
			there := file(t, f)
			if err := f.gate(t, "pics", true); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, there, 0o600); err != nil {
				t.Fatal(err)
			}
			rep, err := f.push(t, Options{})
			if err == nil || rep.Status == store.RunStatusSuccess {
				t.Fatalf("push: status=%q err=%v, want a failure", rep.Status, err)
			}
			if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, there) {
				t.Fatalf("the foreign file was touched: %v", err)
			}
			if obj, ok := f.remoteObject(t, lone); ok {
				t.Fatalf("recorded %+v for a foreign file", obj)
			}
		})
	}
}

// swappingTransport stores what its swap returns in place of the bytes an
// artifact is staged with.
type swappingTransport struct {
	transport
	swap func(name string, sent []byte) []byte
}

func (s swappingTransport) Put(ctx context.Context, name string, r io.Reader, mtime time.Time) error {
	sent, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	return s.transport.Put(ctx, name, bytes.NewReader(s.swap(name, sent)), mtime)
}

// lyingHashTransport is a server whose hash commands answer wrong.
type lyingHashTransport struct{ transport }

func (l lyingHashTransport) HashFiles(ctx context.Context, names []string, size int64) (map[string]string, error) {
	sums, err := l.transport.HashFiles(ctx, names, size)
	for name, sum := range sums {
		sums[name] = strings.Repeat("0", len(sum))
	}
	return sums, err
}

func (l lyingHashTransport) ServerHash(ctx context.Context, name string) (remoteChecksum, error) {
	cs, err := l.transport.ServerHash(ctx, name)
	cs.Value = strings.Repeat("0", len(cs.Value))
	return cs, err
}

// oversizingTransport reports the file whose name ends in suffix one byte
// longer than it is.
type oversizingTransport struct {
	transport
	suffix string
}

func (o oversizingTransport) Stat(ctx context.Context, name string) (entry, error) {
	e, err := o.transport.Stat(ctx, name)
	if strings.HasSuffix(name, o.suffix) {
		e.size++
	}
	return e, err
}

// An artifact stored as other bytes than were sent lands nowhere, even when
// they are as long and encrypted to the same keys, and neither does one the
// destination reports at another size.
func TestEncryptedPushRecordsNothingItCannotReadBack(t *testing.T) {
	faults := map[string]func(tr transport, key string, other []byte) transport{
		"other bytes": func(tr transport, key string, other []byte) transport {
			return swappingTransport{transport: tr, swap: func(name string, sent []byte) []byte {
				if strings.HasSuffix(name, key) {
					return other
				}
				return sent
			}}
		},
		"another size": func(tr transport, key string, _ []byte) transport {
			return oversizingTransport{transport: tr, suffix: key}
		},
	}
	for name, fault := range faults {
		t.Run(name, func(t *testing.T) {
			encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
				other := f.sealedFor(t, padded(lone))
				key := stagingKey(objectName(f.names(t), mustHex(t, blake3Hex(lone))))
				rep, err := f.pushViaWith(t, Options{Init: true}, func(tr transport) transport {
					return fault(tr, key, other)
				})
				if err == nil || rep.Status == store.RunStatusSuccess {
					t.Fatalf("push: status=%q err=%v, want a failure", rep.Status, err)
				}
				if _, err := os.Stat(f.sealedObjectPath(t, lone)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("the object landed: %v", err)
				}
				if obj, ok := f.remoteObject(t, lone); ok {
					t.Fatalf("recorded %+v", obj)
				}
				f.mustPush(t)
			})
		})
	}
}

func TestEncryptedPushAfterAWipeAndAReset(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		if err := os.RemoveAll(f.dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(f.dst, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, init := range []bool{false, true} {
			if rep, err := f.push(t, Options{Init: init}); !errors.Is(err, ErrRefused) {
				t.Fatalf("push to the wiped root: status=%q err=%v, want a refusal", rep.Status, err)
			}
		}
		if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
			t.Fatal(err)
		}
		f.mustInit(t)
		if got := f.decrypted(t, f.sealedObjectPath(t, lone)); !bytes.Equal(got, padded(lone)) {
			t.Fatalf("object holds %d bytes, want the padded content", len(got))
		}
	})
}

func (f *nativeContentFixture) restoreAll(t *testing.T) map[string]string {
	t.Helper()
	target := t.TempDir()
	rep, err := f.restore(t, RestoreOptions{ToPath: target})
	if err != nil || rep.Status != store.RunStatusSuccess {
		t.Fatalf("restore: status=%q err=%v warnings=%v", rep.Status, err, rep.Warnings)
	}
	return readTree(t, target)
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

func wantRestored(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	for name, body := range want {
		if got[name] != body {
			t.Errorf("%s restored as %q, want %q", name, got[name], body)
		}
	}
}

func allEncryptedContent() map[string]string {
	return map[string]string{"lone.txt": lone, "a.txt": shared[0], "b.txt": shared[1]}
}

func TestEncryptedRestore(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		wantRestored(t, f.restoreAll(t), allEncryptedContent())
	})
}

// Files stored before a key was added and after it restore with the key file
// that holds both.
func TestEncryptedRestoreAcrossAnAddedKey(t *testing.T) {
	encryptedContent(t, func(t *testing.T, _ contentBackend, f *nativeContentFixture) {
		f.mustInit(t)
		_, content := f.keyFile(t)
		grown, err := keys.AddKey(content, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		f.useKeyFile(t, grown)
		later := strings.Repeat("stored after the second key\n", 20)
		f.write(t, "later.txt", later)
		f.index(t)
		f.mustPush(t)
		want := allEncryptedContent()
		want["later.txt"] = later
		wantRestored(t, f.restoreAll(t), want)
	})
}

// An object damaged past the encrypted chunk its content ends in still
// restores. From 4 MiB up, the padding can fill chunks of its own.
func TestEncryptedRestoreSurvivesDamagedPadding(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B").emptyRoot(t)
	body := string(testContent(4<<20 + 1))
	f.write(t, "big.bin", body)
	f.index(t)
	f.mustInit(t)
	cutStored(t, f.sealedObjectPath(t, body), 100)
	wantRestored(t, f.restoreAll(t), map[string]string{"big.bin": body})
}

// A damaged pack still yields the members ahead of the damage.
func TestEncryptedRestoreFromADamagedPack(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1MB").emptyRoot(t)
	bodies := map[string]string{}
	random := testContent(600_000)
	for i, name := range []string{"one.bin", "two.bin", "three.bin"} {
		bodies[name] = string(random[i*200_000 : (i+1)*200_000])
		f.write(t, name, bodies[name])
	}
	f.index(t)
	f.mustInit(t)
	pack, _ := f.onlyPack(t)
	cutStored(t, f.atDestination(filepath.FromSlash(packName(f.names(t), pack.PackKey))), 100)

	target := t.TempDir()
	rep, err := f.restore(t, RestoreOptions{ToPath: target})
	if err == nil && rep.Status == store.RunStatusSuccess {
		t.Fatalf("restore of a damaged pack reports success")
	}
	restored := readTree(t, target)
	if len(restored) != 2 {
		t.Fatalf("restored %d files, want the two ahead of the damage: %v", len(restored), rep.Warnings)
	}
	for name, body := range restored {
		if bodies[name] != body {
			t.Errorf("%s restored with other content", name)
		}
	}
	if !slices.ContainsFunc(rep.Transfer.FailedFiles, func(f FailedFile) bool { return strings.Contains(f.Message, "packs/") }) {
		t.Errorf("failures %v name no pack", rep.Transfer.FailedFiles)
	}
}

// cutStored drops the last n bytes of the file at path.
func cutStored(t *testing.T, path string, n int64) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-n); err != nil {
		t.Fatal(err)
	}
}
