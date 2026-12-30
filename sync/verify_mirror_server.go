package sync

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/store"
)

// checkOnServer has the server's hash command check every copy that records a
// SHA-256, a batch at a time, and returns the copies it gave no answer for. An
// answer can only confirm: a copy it gives another hash for is read back, and
// the read decides.
func (p *mirrorPass) checkOnServer(ctx context.Context, tr transport, copies []mirrorCopy) ([]mirrorCopy, error) {
	asked, err := p.askable(ctx, tr, copies)
	if err != nil {
		return nil, err
	}
	answered := map[string]bool{}
	for _, batch := range batches(asked, func(c mirrorCopy) int64 { return c.SizeBytes }) {
		sums, err := tr.HashFiles(ctx, copyNames(batch), copyBytes(batch))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			break // the command stopped answering, so reads check the rest
		}
		for _, c := range batch {
			sum, ok := sums[c.name]
			if !ok {
				continue
			}
			answered[c.name] = true
			if err := p.judgeServerHash(ctx, tr, c, sum); err != nil {
				return nil, err
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(copies), func(c mirrorCopy) bool { return answered[c.name] }), nil
}

func (p *mirrorPass) judgeServerHash(ctx context.Context, tr transport, c mirrorCopy, sum string) error {
	if sum != c.Checksum.String {
		return p.rereadCopies(ctx, tr, []mirrorCopy{c})
	}
	return p.stamp(ctx, c, store.ChecksumAlgoSHA256, sum, &p.rep.PathsHashed)
}

// askable is the copies the server's answer can speak for: those with a
// recorded SHA-256, in the volumes whose folders its commands see.
func (p *mirrorPass) askable(ctx context.Context, tr transport, copies []mirrorCopy) ([]mirrorCopy, error) {
	sees := map[string]bool{}
	var out []mirrorCopy
	for _, c := range copies {
		if c.ChecksumAlgo.String != store.ChecksumAlgoSHA256 {
			continue
		}
		seen, looked := sees[c.Volume]
		if !looked {
			seen = serverSees(ctx, tr, c.Volume)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			sees[c.Volume] = seen
		}
		if seen {
			out = append(out, c)
		}
	}
	return out, nil
}

// serverSees writes random bytes through sftp into volume's staging and reports
// whether the server's hash command, given that name, hashes exactly those.
// Commands that see other folders than sftp does, as behind a chroot for sftp
// alone, answer for other files. So does a server without xargs or sha256sum,
// or one whose commands compute something else.
func serverSees(ctx context.Context, tr transport, volume string) bool {
	random := make([]byte, sha256.Size)
	_, _ = rand.Read(random)
	name := viewProbeName(volume, hex.EncodeToString(random))
	defer func() { _ = tr.Remove(context.WithoutCancel(ctx), name) }()
	if err := tr.Put(ctx, name, bytes.NewReader(random), time.Now()); err != nil {
		return false
	}
	sums, err := tr.HashFiles(ctx, []string{name}, int64(len(random)))
	if err != nil {
		return false
	}
	want := sha256.Sum256(random)
	return sums[name] == hex.EncodeToString(want[:])
}

func copyNames(copies []mirrorCopy) []string {
	names := make([]string, len(copies))
	for i, c := range copies {
		names[i] = c.name
	}
	return names
}

func copyBytes(copies []mirrorCopy) int64 {
	var total int64
	for _, c := range copies {
		total += c.SizeBytes
	}
	return total
}
