package sync

import (
	"context"
	"io"
	"time"

	"github.com/mbertschler/squirrel/keys"
)

// sealedTransport is an encrypted destination as its content is written and
// read: Put encrypts and Get decrypts. The names, and every other call, are
// those of the transport below, which storedView returns.
type sealedTransport struct {
	transport
	keys *keys.File
	// serverHashes reports that the destination is asked for its own hash of
	// what it stores.
	serverHashes bool
}

// storedView is tr without its encryption: the bytes as they lie on the
// destination. A plain destination's transport is its own stored view.
func storedView(tr transport) transport {
	if sealed, ok := tr.(sealedTransport); ok {
		return sealed.transport
	}
	return tr
}

func (t sealedTransport) Put(ctx context.Context, name string, r io.Reader, mtime time.Time) error {
	_, err := t.putSealed(ctx, name, r, mtime)
	return err
}

// putSealed is Put, returning what the destination stores of the file.
func (t sealedTransport) putSealed(ctx context.Context, name string, r io.Reader, mtime time.Time) (storedBytes, error) {
	s, err := seal(r, t.keys.Recipient(), t.keys.Identities(), t.serverHashes)
	if err != nil {
		return storedBytes{}, err
	}
	defer func() { _ = s.Close() }()
	if err := t.transport.Put(ctx, name, s, mtime); err != nil {
		return storedBytes{}, err
	}
	return s.stored()
}

func (t sealedTransport) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	rc, err := t.transport.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return openSealed(rc, t.keys.Identities())
}
