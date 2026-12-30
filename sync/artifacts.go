package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	gosync "sync"
	"sync/atomic"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

// artifactStore is where a packed push lands its artifacts: a destination
// root, on a local disk or on an sftp server. Names are slash-separated and
// relative to that root, as namer and the layout constants build them. Each
// artifact is staged in the volume's .squirrel-staging/run-<id>/ while BLAKE3
// hashes the bytes sent, flushed, read back — through BLAKE3 on a local disk,
// through the server's hash command on sftp — and renamed onto its name, so
// it lands whole or not at all. Artifacts land a batch at a time, several in
// flight. On an encrypted destination the bytes sent, hashed and read back
// are the encrypted ones, and an artifact found at its name is left unsent.
type artifactStore struct {
	*destinationRoot

	mu gosync.Mutex
	// noServerHash is why the sftp server fingerprinted nothing this push,
	// once a landing found out.
	noServerHash error
}

// root is the destination root as the push may hold it: guarded, so only
// runID's own commits pass (none when runID is 0), and bounded by progress.
func (a *artifactStore) root(ctx context.Context, runID int64) (transport, error) {
	return a.guarded(ctx, nameGuard{runID: runID, content: true, finished: a.runFinished})
}

func (a *artifactStore) exists(ctx context.Context, name string) (bool, error) {
	tr, err := a.root(ctx, 0)
	if err != nil {
		return false, err
	}
	return present(ctx, tr, name)
}

func (a *artifactStore) rootEmpty(ctx context.Context) (bool, error) {
	tr, err := a.root(ctx, 0)
	if err != nil {
		return false, err
	}
	return treeEmpty(ctx, tr, ".")
}

// reconcile removes what finished runs left staged: a partial artifact
// from a crash, a drifted source's copy, or one whose name another run's
// landing already held.
func (a *artifactStore) reconcile(ctx context.Context, rep *Report, runID int64) error {
	tr, err := a.root(ctx, runID)
	if err != nil {
		return err
	}
	return a.clearFinishedStaging(ctx, rep, tr)
}

// artifactPut is one artifact to land: the local file src at name, size
// bytes whose BLAKE3 is sum.
type artifactPut struct {
	name, src string
	size      int64
	sum       []byte
	// pad marks a content object, whose size an encrypted destination hides
	// behind its Padmé size.
	pad bool
}

// landed is what the record of a landed artifact holds: the fingerprint the
// landing confirmed, if any, and the keys its stored file needs, none on a
// plain destination.
type landed struct {
	fingerprint *remoteChecksum
	keys        []string
}

// artifactResult is how one artifact landed, or why it failed.
type artifactResult struct {
	landed
	err error
}

// failedResults is n artifacts that all failed on err.
func failedResults(n int, err error) []artifactResult {
	out := make([]artifactResult, n)
	for i := range out {
		out[i].err = err
	}
	return out
}

// putArtifact lands one artifact through art.
func putArtifact(ctx context.Context, art *artifactStore, runID int64, item artifactPut) (landed, error) {
	r := art.putAll(ctx, runID, []artifactPut{item})[0]
	return r.landed, r.err
}

// putBytes lands body at name through art, staged in a temporary file.
// what names the artifact in error messages.
func putBytes(ctx context.Context, art *artifactStore, runID int64, name string, body []byte, what string) error {
	tmp, err := os.CreateTemp("", "squirrel-meta-*")
	if err != nil {
		return fmt.Errorf("stage %s: %w", what, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", what, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", what, err)
	}
	sum := blake3.Sum256(body)
	if _, err := putArtifact(ctx, art, runID, artifactPut{name: name, src: tmp.Name(), size: int64(len(body)), sum: sum[:]}); err != nil {
		err = fmt.Errorf("upload %s to %s: %w", what, art.where(name), err)
		if errors.Is(err, errReadBackMismatch) || noKeyOpens(err) {
			return fmt.Errorf("%w. The name carries the run number, and an index older than the destination counts from an earlier one: run the sync again, until a number is free", err)
		}
		return err
	}
	return nil
}

// artifactLanding is one artifact on its way through putAll.
type artifactLanding struct {
	artifactPut
	staged string
	// stored is what the destination should hold of the staged artifact.
	stored storedBytes
	// found marks an artifact that had a file at its name already.
	found bool
	res   *artifactResult
}

// putAll takes the artifacts through the steps of a landing, each for all
// of them before the next: stage, flush, confirm, rename, flush. An
// artifact whose step fails drops out; one a stall or cancellation kept
// from the final flush fails too, since only that flush lands it.
func (a *artifactStore) putAll(ctx context.Context, runID int64, items []artifactPut) []artifactResult {
	tr, err := a.root(ctx, runID)
	if err != nil {
		return failedResults(len(items), err)
	}
	out := make([]artifactResult, len(items))
	ls := make([]*artifactLanding, len(items))
	for i, it := range items {
		ls[i] = &artifactLanding{artifactPut: it, staged: stagingName(a.volumeDir(), runID, stagingKey(it.name)), res: &out[i]}
	}
	b := artifactBatch{a: a, tr: tr, n: pushConcurrency(a.dest)}
	b.each(ctx, ls, b.stage)
	if b.flush(ctx, ls, "flush the staged artifacts") {
		b.each(ctx, ls, b.confirmStaged)
		b.each(ctx, ls, b.rename)
		if b.flush(ctx, ls, "flush the landed artifacts", foundDirs(ls)...) {
			return out
		}
	}
	b.abandon(ctx, ls)
	return out
}

// artifactBatch runs the steps of putAll over one batch.
type artifactBatch struct {
	a       *artifactStore
	tr      transport
	n       int
	stalled atomic.Bool
}

// each runs step for every artifact still on its way, n in flight; an
// artifact whose step fails drops out, and a stall starts no more.
func (b *artifactBatch) each(ctx context.Context, ls []*artifactLanding, step func(context.Context, *artifactLanding) error) {
	inFlight(ctx, b.n, pendingArtifacts(ls), b.stalled.Load, func(l *artifactLanding) {
		if err := step(ctx, l); err != nil {
			l.res.err = err
			if errors.Is(err, errTransportStalled) {
				b.stalled.Store(true)
			}
		}
	})
}

// flush makes the batch's last step durable and reports whether it did.
// A flush that fails fails every artifact still on its way; a stalled or
// cancelled batch goes no further.
func (b *artifactBatch) flush(ctx context.Context, ls []*artifactLanding, what string, dirs ...string) bool {
	pending := pendingArtifacts(ls)
	if len(pending) == 0 || b.stalled.Load() || ctx.Err() != nil {
		return false
	}
	if err := b.tr.Flush(ctx, dirs...); err != nil {
		for _, l := range pending {
			l.res.err = fmt.Errorf("%s: %w", what, err)
		}
		return false
	}
	return true
}

// abandon fails every artifact the batch stopped short of landing.
func (b *artifactBatch) abandon(ctx context.Context, ls []*artifactLanding) {
	why := ctx.Err()
	if why == nil {
		why = fmt.Errorf("%w: the batch stopped before the artifact landed", errTransportStalled)
	}
	for _, l := range pendingArtifacts(ls) {
		l.res.err = why
	}
}

func pendingArtifacts(ls []*artifactLanding) []*artifactLanding {
	var out []*artifactLanding
	for _, l := range ls {
		if l.res.err == nil {
			out = append(out, l)
		}
	}
	return out
}

// foundDirs are the directories of the artifacts found at their names,
// which an earlier push may not have flushed.
func foundDirs(ls []*artifactLanding) []string {
	var dirs []string
	for _, l := range pendingArtifacts(ls) {
		if dir := path.Dir(l.name); l.found && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// stage streams an artifact into staging. An encrypted destination is asked
// for the name first: a file there is confirmed by downloading it, so
// nothing is sent beside it.
func (b *artifactBatch) stage(ctx context.Context, l *artifactLanding) error {
	if _, encrypted := b.tr.(sealedTransport); encrypted {
		there, err := present(ctx, b.tr, l.name)
		if err != nil {
			return fmt.Errorf("look for %s: %w", l.name, err)
		}
		if there {
			l.found = true
			return nil
		}
	}
	stored, err := b.a.stage(ctx, b.tr, l.staged, l.artifactPut)
	l.stored = stored
	return err
}

func (b *artifactBatch) confirmStaged(ctx context.Context, l *artifactLanding) error {
	if l.found {
		return nil
	}
	fingerprint, err := b.a.confirm(ctx, b.tr, l.staged, l.stored, true)
	l.res.fingerprint = fingerprint
	if sealed, encrypted := b.tr.(sealedTransport); encrypted {
		l.res.keys = sealed.keys.SealingKeys()
	}
	return err
}

// rename moves the staged artifact onto its name. A name that already
// holds a file is confirmed instead, and never replaced.
func (b *artifactBatch) rename(ctx context.Context, l *artifactLanding) error {
	if !l.found {
		err := b.tr.Rename(ctx, l.staged, l.name)
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		l.found = true
	}
	var err error
	l.res.landed, err = b.adopt(ctx, l)
	return err
}

// adopt confirms the file at an artifact's name. A plain one has to be the
// bytes just sent; an encrypted one differs from anything sent, and has to
// decrypt to the artifact.
func (b *artifactBatch) adopt(ctx context.Context, l *artifactLanding) (landed, error) {
	if sealed, encrypted := b.tr.(sealedTransport); encrypted {
		return b.a.adoptSealed(ctx, sealed, l.artifactPut)
	}
	fingerprint, err := b.a.confirm(ctx, b.tr, l.name, l.stored, false)
	return landed{fingerprint: fingerprint}, err
}

// stage sends the artifact to staged, checks that the source still hashes to
// the artifact's sum, and returns what the destination should store.
func (a *artifactStore) stage(ctx context.Context, tr transport, staged string, it artifactPut) (storedBytes, error) {
	f, err := os.Open(it.src)
	if err != nil {
		return storedBytes{}, fmt.Errorf("open %s: %w", it.src, err)
	}
	defer f.Close()
	b3 := blake3.New()
	counted := &countWriter{w: b3}
	stored, err := send(ctx, tr, staged, io.TeeReader(f, counted), it, !readsBack(a.dest))
	if err != nil {
		return storedBytes{}, fmt.Errorf("stage %s: %w", staged, err)
	}
	if counted.n != it.size || !bytes.Equal(b3.Sum(nil), it.sum) {
		return storedBytes{}, fmt.Errorf("%w: %s sent %d bytes hashing to %s, want %d bytes %s", errContentDrift, it.src, counted.n, hex.EncodeToString(b3.Sum(nil)), it.size, hex.EncodeToString(it.sum))
	}
	e, err := tr.Stat(ctx, staged)
	if err != nil {
		return storedBytes{}, fmt.Errorf("confirm %s: %w", staged, err)
	}
	if e.size != stored.size {
		return storedBytes{}, fmt.Errorf("%s landed with size %d, want %d", staged, e.size, stored.size)
	}
	return stored, nil
}

// send puts the artifact read from src at name and returns what the
// destination should store: src itself on a plain destination, and on an
// encrypted one its encrypted form, padded first for a content object.
func send(ctx context.Context, tr transport, name string, src io.Reader, it artifactPut, serverHashes bool) (storedBytes, error) {
	if sealed, encrypted := tr.(sealedTransport); encrypted {
		if it.pad {
			src = io.MultiReader(src, io.LimitReader(zeroReader{}, paddedSize(it.size)-it.size))
		}
		return sealed.putSealed(ctx, name, src, time.Now())
	}
	var server hash.Hash
	if serverHashes {
		server = sha256.New()
		src = io.TeeReader(src, server)
	}
	if err := tr.Put(ctx, name, src, time.Now()); err != nil {
		return storedBytes{}, err
	}
	return storedBytes{size: it.size, blake3: it.sum, serverHash: hexSum(server)}, nil
}

// confirm checks that name stores the bytes wanted — read back through
// BLAKE3 on a local disk, hashed by the server's command on sftp — and
// returns the fingerprint that earns. An sftp server without the command
// confirms nothing and fingerprints nothing: a staged artifact is committed
// with its fingerprint pending; one already at its name on a plain
// destination — a crash between its landing and its record, or an earlier
// failed run's orphan — is downloaded and hashed instead, because squirrel
// never replaces it.
func (a *artifactStore) confirm(ctx context.Context, tr transport, name string, want storedBytes, staged bool) (*remoteChecksum, error) {
	stored := storedView(tr)
	if !readsBack(a.dest) {
		cs, err := stored.ServerHash(ctx, name)
		switch {
		case err == nil && cs.Value == want.serverHash:
			return &cs, nil
		case err == nil:
			return nil, fmt.Errorf("%w: %s hashes to %s %s on the server, sent %s", errReadBackMismatch, name, cs.Algo, cs.Value, want.serverHash)
		case !errors.Is(err, errNoServerHash):
			return nil, fmt.Errorf("hash %s on the server: %w", name, err)
		}
		a.noteNoServerHash(err)
		if staged {
			return nil, nil
		}
	}
	got, err := readBack(ctx, stored, name)
	if err != nil {
		return nil, fmt.Errorf("read back %s: %w", name, err)
	}
	if !bytes.Equal(got, want.blake3) {
		return nil, fmt.Errorf("%w: %s hashes to %s, sent %s — squirrel never replaces it; inspect it", errReadBackMismatch, name, hex.EncodeToString(got), hex.EncodeToString(want.blake3))
	}
	if !readsBack(a.dest) {
		return nil, nil
	}
	return &remoteChecksum{Algo: store.ChecksumAlgoBlake3, Value: hex.EncodeToString(got)}, nil
}

func (a *artifactStore) noteNoServerHash(why error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noServerHash = why
}

// warnUnfingerprinted reports the artifacts under dir that landed without a
// fingerprint: an sftp server that runs no hash command squirrel trusts.
func (a *artifactStore) warnUnfingerprinted(rep *Report, dir string, count int) {
	if count == 0 {
		return
	}
	rep.Warnings = append(rep.Warnings, fmt.Sprintf("destination %q: %d artifact(s) under %s/ landed without a fingerprint (%v); they stay pending, so the destination cannot gate offload for them", a.dest.Name, count, dir, a.noServerHash))
}

// shelf is the volume's .squirrel-index/, reached through runID's guarded
// transport.
func (a *artifactStore) shelf(runID int64) *snapshotShelf {
	return &snapshotShelf{
		open:      func(ctx context.Context) (transport, error) { return a.root(ctx, runID) },
		volumeDir: a.volumeDir,
		runID:     runID,
	}
}

func hexSum(h hash.Hash) string {
	if h == nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
