package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/volmark"
)

// ageMagic is how every file squirrel encrypts begins.
const ageMagic = "age-encryption.org/"

// packedFileName matches the name a packed destination gives an object, a pack
// or a placement map.
var packedFileName = regexp.MustCompile(`^([0-9a-f]{64}|map-[0-9]+)$`)

// refuseUnencryptedPacks fails on a root that holds packed files that aren't
// encrypted, which an older squirrel wrote.
func refuseUnencryptedPacks(ctx context.Context, dest *config.Destination, tr transport) error {
	for _, dir := range []string{PacksDirName, ObjectsDirName} {
		name, err := unencryptedPackedFile(ctx, tr, dir)
		if err != nil {
			return fmt.Errorf("destination %q: look for unencrypted packed files in %s/: %w", dest.Name, dir, err)
		}
		if name != "" {
			return fmt.Errorf("destination %q: the root holds packed files that aren't encrypted, %s among them, which squirrel no longer reads or writes: bring back what you offloaded there with the older squirrel, then %s — see the upgrading guide: %w",
				dest.Name, name, newDestinationAdvice, ErrRefused)
		}
	}
	return nil
}

// unencryptedPackedFile names the first packed file in dir when it isn't
// encrypted, and is "" otherwise. A directory with a volume marker is that
// volume's mirror, whatever it is called.
func unencryptedPackedFile(ctx context.Context, tr transport, dir string) (string, error) {
	e, err := tr.Stat(ctx, dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && e.kind != kindDir {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	entries, err := tr.List(ctx, dir)
	if err != nil || slices.ContainsFunc(entries, func(e entry) bool { return e.name == volmark.MarkerName }) {
		return "", err
	}
	i := slices.IndexFunc(entries, func(e entry) bool { return e.kind == kindFile && packedFileName.MatchString(e.name) })
	if i < 0 {
		return "", nil
	}
	name := path.Join(dir, entries[i].name)
	encrypted, err := startsWith(ctx, tr, name, ageMagic)
	if err != nil || encrypted {
		return "", err
	}
	return name, nil
}

// startsWith reports whether the file at name begins with prefix.
func startsWith(ctx context.Context, tr transport, name, prefix string) (bool, error) {
	rc, err := tr.Get(ctx, name)
	if err != nil {
		return false, err
	}
	defer func() { _ = rc.Close() }()
	head := make([]byte, len(prefix))
	_, err = io.ReadFull(ctxReader{ctx: ctx, r: rc}, head)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	return err == nil && string(head) == prefix, err
}
