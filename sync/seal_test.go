package sync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"testing/iotest"
	"time"

	"filippo.io/age"
	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/keys"
)

// testKeyFile is a throwaway key file of n keys, and its content.
func testKeyFile(t *testing.T, n int) (*keys.File, []byte) {
	t.Helper()
	var content []byte
	for range n {
		var err error
		if content, err = keys.AddKey(content, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	f, err := keys.Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	return f, content
}

func testContent(size int) []byte {
	content := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{byte(size)}).Read(content)
	return content
}

func sealBytes(t *testing.T, f *keys.File, content []byte) []byte {
	t.Helper()
	s, err := seal(bytes.NewReader(content), f.Recipient(), f.Identities(), false)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// unsealBytes opens sealed and reads it to its end.
func unsealBytes(identities []age.Identity, sealed []byte) ([]byte, error) {
	rc, err := openSealed(io.NopCloser(bytes.NewReader(sealed)), identities)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

var sealSizes = []int{0, 1, sealChunkSize - 1, sealChunkSize, sealChunkSize + 1, 2 * sealChunkSize, 3<<20 + 12345}

func TestSealRoundTrip(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	for _, size := range sealSizes {
		content := testContent(size)
		s, err := seal(bytes.NewReader(content), f.Recipient(), f.Identities(), true)
		if err != nil {
			t.Fatalf("seal %d bytes: %v", size, err)
		}
		if _, err := s.stored(); !errors.Is(err, errSealUnfinished) {
			t.Fatalf("stored before the end = %v, want errSealUnfinished", err)
		}
		sealed, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("read %d sealed bytes: %v", size, err)
		}
		if n, err := s.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("read past the end = %d, %v, want io.EOF", n, err)
		}
		assertStored(t, s, sealed)
		got, err := unsealBytes(f.Identities(), sealed)
		if err != nil || !bytes.Equal(got, content) {
			t.Fatalf("open %d sealed bytes: got %d bytes, %v", size, len(got), err)
		}
	}
}

func assertStored(t *testing.T, s *sealer, sealed []byte) {
	t.Helper()
	stored, err := s.stored()
	if err != nil {
		t.Fatal(err)
	}
	b3 := blake3.Sum256(sealed)
	sha := sha256.Sum256(sealed)
	if stored.size != int64(len(sealed)) || !bytes.Equal(stored.blake3, b3[:]) || stored.serverHash != hex.EncodeToString(sha[:]) {
		t.Fatalf("stored = %d bytes, %x, %s; the stream held %d bytes, %x, %x", stored.size, stored.blake3, stored.serverHash, len(sealed), b3, sha)
	}
}

// A source and a reader that move one byte at a time give the same stream.
func TestSealOneByteAtATime(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	content := testContent(sealChunkSize + 3)
	s, err := seal(iotest.OneByteReader(bytes.NewReader(content)), f.Recipient(), f.Identities(), false)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := io.ReadAll(iotest.OneByteReader(s))
	if err != nil {
		t.Fatal(err)
	}
	got, err := unsealBytes(f.Identities(), sealed)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("open: got %d bytes, %v", len(got), err)
	}
	if stored, err := s.stored(); err != nil || stored.size != int64(len(sealed)) || stored.serverHash != "" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
}

func TestSealHoldsAFewChunks(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	const size = 32 << 20
	s, err := seal(io.LimitReader(rand.NewChaCha8([32]byte{}), size), f.Recipient(), f.Identities(), false)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 7919)
	for {
		_, err := s.Read(buf)
		if held := s.pending.Cap() + s.unchecked.Cap(); held > 8*sealChunkSize {
			t.Fatalf("the sealer holds %d bytes", held)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if stored, err := s.stored(); err != nil || stored.size < size {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
}

func TestSealRefusesARecipientOutsideTheKeys(t *testing.T) {
	f, _ := testKeyFile(t, 2)
	outside, _ := testKeyFile(t, 1)
	s, err := seal(bytes.NewReader(testContent(10)), outside.Recipient(), f.Identities(), false)
	var noMatch *age.NoIdentityMatchError
	if s != nil || !errors.As(err, &noMatch) {
		t.Fatalf("seal to an outside recipient = %v, %v, want *age.NoIdentityMatchError", s, err)
	}
}

func TestSealFailsWhenTheOutputDiffers(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	for name, tamper := range map[string]func(*sealer){
		"a changed byte":    func(s *sealer) { s.unchecked.Bytes()[0] ^= 1 },
		"content left over": func(s *sealer) { s.unchecked.WriteByte(0) },
	} {
		s, err := seal(bytes.NewReader(testContent(3*sealChunkSize)), f.Recipient(), f.Identities(), false)
		if err != nil {
			t.Fatal(err)
		}
		for s.unchecked.Len() == 0 {
			if _, err := s.Read(make([]byte, 1000)); err != nil {
				t.Fatal(err)
			}
		}
		tamper(s)
		if _, err := io.ReadAll(s); !errors.Is(err, errInlineCheck) {
			t.Errorf("%s: read = %v, want errInlineCheck", name, err)
		}
		if _, err := s.stored(); !errors.Is(err, errSealUnfinished) {
			t.Errorf("%s: stored = %v, want errSealUnfinished", name, err)
		}
	}
}

// atEndOfSource calls do when r has no more to give.
type atEndOfSource struct {
	r  io.Reader
	do func()
}

func (a atEndOfSource) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err == io.EOF {
		a.do()
	}
	return n, err
}

// Content the source gave that the encrypted bytes end without returning
// fails the check.
func TestSealFailsWhenContentIsLeftAtTheEnd(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	var s *sealer
	src := atEndOfSource{r: bytes.NewReader(testContent(3 * sealChunkSize)), do: func() { s.unchecked.WriteByte(0) }}
	s, err := seal(src, f.Recipient(), f.Identities(), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(s); !errors.Is(err, errInlineCheck) {
		t.Fatalf("read = %v, want errInlineCheck", err)
	}
}

func TestSealReportsTheSourceFailure(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	broken := errors.New("the source broke")
	for _, failure := range []error{broken, io.ErrUnexpectedEOF} {
		for _, after := range []int{0, 1, sealChunkSize, sealChunkSize + 1, 3 * sealChunkSize} {
			src := io.MultiReader(bytes.NewReader(testContent(after)), iotest.ErrReader(failure))
			s, err := seal(src, f.Recipient(), f.Identities(), false)
			if err == nil {
				_, err = io.ReadAll(s)
				if _, serr := s.stored(); !errors.Is(serr, errSealUnfinished) {
					t.Errorf("after %d bytes: stored = %v, want errSealUnfinished", after, serr)
				}
			}
			if !errors.Is(err, failure) {
				t.Errorf("after %d bytes: err = %v, want %v", after, err, failure)
			}
		}
	}
}

func TestSealedReadAfterClose(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	s, err := seal(bytes.NewReader(testContent(1<<20)), f.Recipient(), f.Identities(), false)
	if err != nil {
		t.Fatal(err)
	}
	reading, done := make(chan struct{}), make(chan error)
	go func() {
		buf := make([]byte, 100)
		_, err := s.Read(buf)
		close(reading)
		for err == nil {
			_, err = s.Read(buf)
		}
		done <- err
	}()
	<-reading
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, errSealClosed) && !errors.Is(err, io.EOF) {
		t.Fatalf("the read that was going on ended in %v", err)
	}
	if n, err := s.Read(make([]byte, 100)); n != 0 || !errors.Is(err, errSealClosed) {
		t.Fatalf("read after Close = %d, %v, want errSealClosed", n, err)
	}
}

// ageParts are the offsets where the header ends and each chunk of the
// payload starts and ends.
func ageParts(t *testing.T, sealed []byte) (header int, ends []int) {
	t.Helper()
	mac := bytes.Index(sealed, []byte("\n--- "))
	if mac < 0 {
		t.Fatal("no end of header")
	}
	header = mac + 1 + bytes.IndexByte(sealed[mac+1:], '\n') + 1
	const nonce, encryptedChunk = 16, sealChunkSize + 16
	for end := header + nonce; end < len(sealed); {
		ends = append(ends, end)
		end = min(end+encryptedChunk, len(sealed))
	}
	return header, append(ends, len(sealed))
}

func assertRefused(t *testing.T, f *keys.File, sealed []byte, what string, at int) {
	t.Helper()
	if _, err := unsealBytes(f.Identities(), sealed); err == nil {
		t.Errorf("%s at %d opened", what, at)
	}
}

// Every byte of a small file, flipped, and every length it can be cut to.
func TestOpenSealedRefusesEveryFlipAndCutOfASmallFile(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	for _, size := range []int{0, 5} {
		sealed := sealBytes(t, f, testContent(size))
		for i := range sealed {
			flipped := slices.Clone(sealed)
			flipped[i] ^= 1
			assertRefused(t, f, flipped, "a flipped byte", i)
			assertRefused(t, f, sealed[:i], "a cut", i)
		}
	}
}

func TestOpenSealedRefusesDamageAndCutsOfAChunkedFile(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	for _, size := range []int{2 * sealChunkSize, 2*sealChunkSize + 5} {
		sealed := sealBytes(t, f, testContent(size))
		header, ends := ageParts(t, sealed)
		for _, boundary := range append([]int{header}, ends...) {
			for _, at := range []int{boundary - 1, boundary, boundary + 1} {
				if at >= len(sealed) {
					continue
				}
				assertRefused(t, f, sealed[:at], "a cut", at)
				flipped := slices.Clone(sealed)
				flipped[at] ^= 0x80
				assertRefused(t, f, flipped, "a flipped byte", at)
			}
		}
		first, second := sealed[ends[0]:ends[1]], sealed[ends[1]:ends[2]]
		assertRefused(t, f, slices.Concat(sealed[:ends[0]], second, first, sealed[ends[2]:]), "swapped chunks", ends[0])
		assertRefused(t, f, slices.Concat(sealed[:ends[0]], sealed[ends[1]:]), "a dropped chunk", ends[0])
		assertRefused(t, f, slices.Concat(sealed, []byte{0}), "a byte added", len(sealed))
		assertRefused(t, f, slices.Concat(sealed, sealed), "a second file added", len(sealed))
	}
}

func TestOpenSealedReportsTheSourceFailure(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	sealed := sealBytes(t, f, testContent(3*sealChunkSize))
	broken := errors.New("the connection broke")
	for _, failure := range []error{broken, io.ErrUnexpectedEOF} {
		for _, after := range []int{0, 100, 2000, sealChunkSize + 2000, len(sealed) - 1} {
			src := io.MultiReader(bytes.NewReader(sealed[:after]), iotest.ErrReader(failure))
			rc, err := openSealed(io.NopCloser(src), f.Identities())
			if err == nil {
				_, err = io.ReadAll(rc)
			}
			if !errors.Is(err, failure) {
				t.Errorf("after %d bytes: err = %v, want %v", after, err, failure)
			}
		}
	}
}

type closeCounter struct {
	io.Reader
	closed int
}

func (c *closeCounter) Close() error {
	c.closed++
	return nil
}

func TestOpenSealedClosesItsSource(t *testing.T) {
	f, _ := testKeyFile(t, 1)
	other, _ := testKeyFile(t, 1)
	sealed := sealBytes(t, f, testContent(10))

	refused := &closeCounter{Reader: bytes.NewReader(sealed)}
	var noMatch *age.NoIdentityMatchError
	if _, err := openSealed(refused, other.Identities()); !errors.As(err, &noMatch) || refused.closed != 1 {
		t.Fatalf("open with another key = %v, closed %d times", err, refused.closed)
	}

	opened := &closeCounter{Reader: bytes.NewReader(sealed)}
	rc, err := openSealed(opened, f.Identities())
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil || opened.closed != 1 {
		t.Fatalf("Close = %v, closed %d times", err, opened.closed)
	}
}

func TestAKeyAddedLaterStillOpensAnEarlierFile(t *testing.T) {
	one, content := testKeyFile(t, 1)
	sealed := sealBytes(t, one, testContent(10))
	grown, err := keys.AddKey(content, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	two, err := keys.Parse(grown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unsealBytes(two.Identities(), sealed); err != nil {
		t.Fatalf("open an earlier file: %v", err)
	}
	if _, err := unsealBytes(one.Identities(), sealBytes(t, two, testContent(10))); err == nil {
		t.Fatal("the earlier key alone opened a file encrypted after the new one was added")
	}
}

func TestStockAgeAgreesWithSeal(t *testing.T) {
	ageTool, err := exec.LookPath("age")
	if err != nil {
		t.Skip("age is not installed")
	}
	f, content := testKeyFile(t, 2)
	keyFile := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(keyFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, sealChunkSize + 1} {
		plain := testContent(size)
		got := runAge(t, ageTool, sealBytes(t, f, plain), "-d", "-i", keyFile)
		if !bytes.Equal(got, plain) {
			t.Fatalf("age opened %d sealed bytes as %d bytes", size, len(got))
		}
		theirs := runAge(t, ageTool, plain, "-r", f.Recipient().String())
		got, err := unsealBytes(f.Identities(), theirs)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("open what age sealed: got %d bytes, %v", len(got), err)
		}
	}
}

func runAge(t *testing.T, ageTool string, input []byte, args ...string) []byte {
	t.Helper()
	var out, stderr bytes.Buffer
	cmd := exec.Command(ageTool, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("age: %v: %s", err, stderr.String())
	}
	return out.Bytes()
}
