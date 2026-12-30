package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// errReadBackMismatch marks a stored file whose bytes, checked, are not the
// bytes squirrel sent: the destination kept something else.
var errReadBackMismatch = errors.New("the stored bytes read back differently from the bytes sent")

// readsBack reports whether dest is a disk squirrel reads back, BLAKE3 over
// what it just stored, before trusting it: a local destination. On sftp
// squirrel asks the server's hash command first, and downloads a file to
// prove a mirror copy the server does not confirm, or to confirm one it finds
// already at an artifact's name.
func readsBack(dest *config.Destination) bool {
	return dest.Type == "local"
}

// readBack hashes the file at name as the destination returns it. The
// local transport reads past the page cache where the platform allows, so
// the hash covers what reached the disk.
func readBack(ctx context.Context, tr transport, name string) ([]byte, error) {
	h := blake3.New()
	if err := readStored(ctx, tr, name, h); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// readStored copies the file at name, as the destination returns it, into w.
func readStored(ctx context.Context, tr transport, name string, w io.Writer) error {
	rc, err := tr.Get(ctx, name)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	_, err = io.CopyBuffer(w, ctxReader{ctx: ctx, r: rc}, make([]byte, copyBufferSize))
	return err
}

// copyRead is what one read of a mirror copy gave, in lowercase hex.
type copyRead struct {
	blake3, sha256 string
}

func readCopy(ctx context.Context, tr transport, name string) (copyRead, error) {
	b, s := blake3.New(), sha256.New()
	if err := readStored(ctx, tr, name, io.MultiWriter(b, s)); err != nil {
		return copyRead{}, err
	}
	return copyRead{blake3: hex.EncodeToString(b.Sum(nil)), sha256: hex.EncodeToString(s.Sum(nil))}, nil
}

// fingerprint is what the read earns r's row on dest, and whether the bytes
// read are r's content. A row keeps the algorithm it records; one without
// takes SHA-256 on sftp, which the server's command computes too, and BLAKE3
// on a disk.
func (c copyRead) fingerprint(dest *config.Destination, r store.RemotePath) (algo, checksum string, matches bool) {
	content := hex.EncodeToString(r.Blake3)
	switch {
	case r.ChecksumAlgo.String == store.ChecksumAlgoBlake3:
		return store.ChecksumAlgoBlake3, c.blake3, c.blake3 == r.Checksum.String
	case r.ChecksumAlgo.String == store.ChecksumAlgoSHA256 || !readsBack(dest):
		return store.ChecksumAlgoSHA256, c.sha256, c.blake3 == content
	default:
		return store.ChecksumAlgoBlake3, c.blake3, c.blake3 == content
	}
}
