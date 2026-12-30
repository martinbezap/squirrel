package sync

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync/atomic"

	"filippo.io/age"
	"github.com/zeebo/blake3"
)

// sealChunkSize is the plaintext of one chunk of an age file.
const sealChunkSize = 64 << 10

// errInlineCheck reports encrypted output that did not decrypt to the
// content that went in.
var errInlineCheck = errors.New("the encrypted bytes do not decrypt to the file's content")

// errSealClosed reports a read of a sealed stream after its Close.
var errSealClosed = errors.New("the encrypted stream is closed")

// errSealUnfinished reports a sealed stream that did not end in io.EOF, so
// there is nothing to say about what a destination stores of it.
var errSealUnfinished = errors.New("the encrypted stream was not sent in full")

// storedBytes describes what a destination stores of one encrypted file.
type storedBytes struct {
	size   int64
	blake3 []byte
	// serverHash is in serverHashAlgo, "" where no server hashes the file.
	serverHash string
}

// storedHash takes the bytes of an encrypted file as they are written to it.
type storedHash struct {
	size   int64
	blake3 *blake3.Hasher
	server hash.Hash // nil where no server hashes the file
}

func newStoredHash(serverHashes bool) *storedHash {
	h := &storedHash{blake3: blake3.New()}
	if serverHashes {
		h.server = sha256.New()
	}
	return h
}

func (h *storedHash) Write(p []byte) (int, error) {
	h.size += int64(len(p))
	_, _ = h.blake3.Write(p)
	if h.server != nil {
		_, _ = h.server.Write(p)
	}
	return len(p), nil
}

func (h *storedHash) stored() storedBytes {
	return storedBytes{size: h.size, blake3: h.blake3.Sum(nil), serverHash: hexSum(h.server)}
}

// causeReader remembers why its reader failed: age reports some failures of
// its source as damage to the file.
type causeReader struct {
	r   io.Reader
	err error
}

func (c *causeReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}

// cause is the reader's own failure when it had one, else err.
func (c *causeReader) cause(err error) error {
	if c.err != nil {
		return c.err
	}
	return err
}

// undecryptableError is a stored file that was read and did not decrypt.
type undecryptableError struct{ error }

func (e undecryptableError) Unwrap() error { return e.error }

// openFailure is why a stored file gave no content: the reader's own failure
// when it had one, else that the file does not decrypt.
func (c *causeReader) openFailure(err error) error {
	if c.err != nil {
		return c.err
	}
	return undecryptableError{err}
}

// sealer is the encrypted form of a source, read as a stream. It decrypts
// what it encrypts and compares that with the source, and ends in io.EOF
// only when all of the source came back. It holds a few chunks of memory
// whatever the size. One goroutine reads it; Close is safe from any other.
type sealer struct {
	src    causeReader
	opened io.Reader // decrypts the sealer's own output
	chunk  []byte
	// unchecked is source content the decrypt side has yet to give back.
	unchecked bytes.Buffer
	// pending is encrypted output yet to be read.
	pending bytes.Buffer
	sum     *storedHash
	done    bool  // the whole source passed the check
	err     error // why the stream failed
	closed  atomic.Bool
	result  atomic.Pointer[storedBytes]
}

// seal encrypts src to recipient and checks the output with identities, the
// keys that have to open it. A recipient none of them opens is refused here,
// before any byte is handed out.
func seal(src io.Reader, recipient age.Recipient, identities []age.Identity, serverHashes bool) (*sealer, error) {
	s := &sealer{src: causeReader{r: src}, chunk: make([]byte, sealChunkSize), sum: newStoredHash(serverHashes)}
	encrypted, err := age.EncryptReader(io.TeeReader(&s.src, &s.unchecked), recipient)
	if err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}
	s.opened, err = age.Decrypt(io.TeeReader(encrypted, &s.pending), identities...)
	if err != nil {
		return nil, fmt.Errorf("check the encrypted output: %w", s.src.cause(err))
	}
	return s, nil
}

func (s *sealer) Read(p []byte) (int, error) {
	if s.closed.Load() {
		return 0, errSealClosed
	}
	for s.pending.Len() == 0 && !s.done && s.err == nil {
		s.done, s.err = s.checkChunk()
	}
	if s.err != nil {
		return 0, s.err
	}
	if s.pending.Len() == 0 {
		stored := s.sum.stored()
		s.result.Store(&stored)
		return 0, io.EOF
	}
	n, _ := s.pending.Read(p)
	_, _ = s.sum.Write(p[:n])
	return n, nil
}

// checkChunk encrypts and decrypts the next part of the source and compares.
// It is done when all of the source came back.
func (s *sealer) checkChunk() (done bool, err error) {
	n, err := s.opened.Read(s.chunk)
	if !bytes.Equal(s.chunk[:n], s.unchecked.Next(n)) {
		return false, errInlineCheck
	}
	switch {
	case err == nil:
		return false, nil
	case err != io.EOF:
		return false, fmt.Errorf("encrypt: %w", s.src.cause(err))
	case s.unchecked.Len() > 0:
		return false, errInlineCheck
	}
	return true, nil
}

// Close ends the stream: a Read that follows fails, so a transport that was
// given up on can't go on to send the whole file.
func (s *sealer) Close() error {
	s.closed.Store(true)
	return nil
}

// stored describes the bytes the sealer handed out, once it ended in io.EOF.
func (s *sealer) stored() (storedBytes, error) {
	if stored := s.result.Load(); stored != nil {
		return *stored, nil
	}
	return storedBytes{}, errSealUnfinished
}

// unsealer is the content of an encrypted file.
type unsealer struct {
	io.Closer
	src   *causeReader
	plain io.Reader
}

// openSealed decrypts rc with whichever of identities opens it. The content
// ends in io.EOF only after the whole file authenticated; a damaged or cut
// file ends in another error. openSealed owns rc: Close closes it, and so
// does a refused header.
func openSealed(rc io.ReadCloser, identities []age.Identity) (io.ReadCloser, error) {
	src := &causeReader{r: rc}
	plain, err := age.Decrypt(src, identities...)
	if err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("decrypt: %w", src.openFailure(err))
	}
	return &unsealer{Closer: rc, src: src, plain: plain}, nil
}

func (u *unsealer) Read(p []byte) (int, error) {
	n, err := u.plain.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = fmt.Errorf("decrypt: %w", u.src.openFailure(err))
	}
	return n, err
}
