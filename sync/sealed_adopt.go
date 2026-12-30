package sync

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

// zeroReader is the padding of a content object.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// adoptSealed confirms a file found at an artifact's name on an encrypted
// destination: downloaded, it has to decrypt to the artifact, padding
// included, and it is never replaced. Its fingerprint is the hash of the
// downloaded bytes, which an sftp server's own hash has to equal, and it needs
// the key that opened it.
func (a *artifactStore) adoptSealed(ctx context.Context, tr sealedTransport, it artifactPut) (landed, error) {
	stored, opener, err := downloadSealed(ctx, tr, it, !readsBack(a.dest))
	if err != nil {
		return landed{}, fmt.Errorf("%s is at its name already, and squirrel never replaces it; inspect it: %w", it.name, err)
	}
	found := landed{keys: tr.keys.NeededKeys(opener)}
	if readsBack(a.dest) {
		found.fingerprint = &remoteChecksum{Algo: store.ChecksumAlgoBlake3, Value: hex.EncodeToString(stored.blake3)}
		return found, nil
	}
	cs, err := tr.ServerHash(ctx, it.name)
	switch {
	case errors.Is(err, errNoServerHash):
		a.noteNoServerHash(err)
		return found, nil
	case err != nil:
		return landed{}, fmt.Errorf("hash %s on the server: %w", it.name, err)
	case cs.Value != stored.serverHash:
		return landed{}, fmt.Errorf("%w: %s hashes to %s %s on the server, and what it sends hashes to %s", errReadBackMismatch, it.name, cs.Algo, cs.Value, stored.serverHash)
	}
	found.fingerprint = &cs
	return found, nil
}

// downloadSealed reads the encrypted file at it.name to its end, checks that
// it holds the artifact, and returns what the destination stores of it and the
// fingerprint of the key that opened it.
func downloadSealed(ctx context.Context, tr sealedTransport, it artifactPut, serverHashes bool) (stored storedBytes, opener string, err error) {
	rc, err := tr.transport.Get(ctx, it.name)
	if err != nil {
		return storedBytes{}, "", err
	}
	sum := newStoredHash(serverHashes)
	content, err := openSealed(struct {
		io.Reader
		io.Closer
	}{io.TeeReader(ctxReader{ctx: ctx, r: rc}, sum), rc}, tr.keys.IdentitiesNotingOpener(&opener))
	if err != nil {
		return storedBytes{}, "", err
	}
	defer func() { _ = content.Close() }()
	size := it.size
	if it.pad {
		size = paddedSize(size)
	}
	h := blake3.New()
	head, err := io.CopyN(h, content, it.size)
	if err != nil && !errors.Is(err, io.EOF) {
		return storedBytes{}, "", err
	}
	rest, err := io.Copy(io.Discard, content)
	if err != nil {
		return storedBytes{}, "", err
	}
	if head+rest != size || !bytes.Equal(h.Sum(nil), it.sum) {
		return storedBytes{}, "", fmt.Errorf("%w: it holds %d bytes of other content, want %d bytes starting with %s", errReadBackMismatch, head+rest, size, hex.EncodeToString(it.sum))
	}
	stored = sum.stored()
	if want := sealedSize(size); stored.size != want {
		return storedBytes{}, "", fmt.Errorf("%w: it holds the content in a file of %d bytes, and squirrel writes one of %d", errReadBackMismatch, stored.size, want)
	}
	return stored, opener, nil
}
