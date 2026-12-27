package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// transportChecksums reads a native destination's checksums through
// squirrel's own transport: a local disk's artifacts are read back through
// BLAKE3, and through any other hash their upload rows recorded; an sftp
// server's are hashed by its hash command, and fingerprint nothing on a
// server without one. The hashes are of the bytes as the destination stores
// them, so an encrypted artifact is hashed without decrypting it.
type transportChecksums struct {
	tr    transport
	dest  *config.Destination
	names namer
	// volumes are the ones whose marker the root held when the pass began.
	volumes []string
}

// list is the names of the files in dir. A dir that does not exist holds none.
func (c transportChecksums) list(ctx context.Context, dir string) (map[string]bool, error) {
	entries, err := c.tr.List(ctx, dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list %s/ on %q: %w", dir, c.dest.Name, err)
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.kind == kindFile {
			names[e.name] = true
		}
	}
	return names, nil
}

// stillThere reports whether the file at name is there.
func (c transportChecksums) stillThere(ctx context.Context, name string) (bool, error) {
	e, err := c.tr.Stat(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look again at %s: %w", name, err)
	}
	return e.kind == kindFile, nil
}

// hash is the checksums of the file at name: its BLAKE3, and the hash its
// row recorded when this machine computes that one too, read back from a
// local disk; the server's hash command's answer on sftp. It is nil when
// the sftp server cannot answer for the row: no command squirrel trusts, or
// a row recorded under another hash_algo.
func (c transportChecksums) hash(ctx context.Context, name, recorded string) (map[string]string, error) {
	if !readsBack(c.dest) {
		if recorded != "" && recorded != c.dest.HashAlgo {
			return nil, nil
		}
		cs, err := c.tr.ServerHash(ctx, name)
		if errors.Is(err, errNoServerHash) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]string{cs.Algo: cs.Value}, nil
	}
	hashers := map[string]hash.Hash{store.ChecksumAlgoBlake3: blake3.New()}
	if h := newArtifactHash(recorded); h != nil {
		hashers[recorded] = h
	}
	writers := make([]io.Writer, 0, len(hashers))
	for _, h := range hashers {
		writers = append(writers, h)
	}
	if err := copyOut(ctx, storedView(c.tr), name, io.MultiWriter(writers...)); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(hashers))
	for algo, h := range hashers {
		out[algo] = hex.EncodeToString(h.Sum(nil))
	}
	return out, nil
}

// unreadFiles are the files a pass could not read although the destination
// still answered: how many, and why the first of them failed.
type unreadFiles struct {
	count int
	first error
}

// note records that reading one file failed with readErr. It hands readErr
// back, to end the pass at once, when the pass was cancelled or the root no
// longer shows the volumes' markers: a disk or a server that is gone says
// nothing about its files.
func (u *unreadFiles) note(ctx context.Context, tr transport, dest *config.Destination, names namer, volumes []string, readErr error) error {
	if ctx.Err() != nil || requireVolumeMarkers(ctx, tr, dest, names, volumes) != nil {
		return readErr
	}
	u.add(unreadFiles{count: 1, first: readErr})
	return nil
}

func (u *unreadFiles) add(more unreadFiles) {
	if u.first == nil {
		u.first = more.first
	}
	u.count += more.count
}

// err is what fails a pass that left files unread, once it has checked the
// others.
func (u unreadFiles) err() error {
	if u.count == 0 {
		return nil
	}
	return fmt.Errorf("%d file(s) could not be read, the first: %w", u.count, u.first)
}
