package sync

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// archiveRestore restores a packed destination back to the local filesystem,
// read-only against both the index and the destination. It resolves each
// requested path to a content hash from the local index, locates the bytes (a
// per-hash object under objects/, or a member inside a tar.zst pack under
// packs/), fetches them through squirrel's own transport, and re-hashes every
// extracted content to BLAKE3 before writing: the misplacement/corruption
// check the offset/length pack slicing needs. Packs are fetched once per pack
// and every requested member is extracted from that single stream.
type archiveRestore struct {
	store *store.Store
	// fetchTo copies one destination-root artifact over the local file at
	// localPath, at most limit bytes of it unless limit is negative. What
	// arrived before a failure stays in the file.
	fetchTo func(ctx context.Context, name, localPath string, limit int64) error
	// tr is the destination's read-only transport, nil on a dry run.
	tr     transport
	names  namer
	vol    *config.Volume
	dest   *config.Destination
	volID  int64
	placer restorePlacer
	dryRun bool
}

// restoreArchive orchestrates one packed restore: it
// wires the restorer, runs it, and writes the kind='restore' runs row's
// terminal state. A fatal error (nothing counted as an individual failure)
// is turned into a synthesised failed-file so the runs row carries the
// reason. Read-only against the index and destination throughout.
func restoreArchive(ctx context.Context, s *store.Store, vol *config.Volume, dest *config.Destination, volID, runID int64, targetInPlace bool, opts RestoreOptions, rep *Report) error {
	rep.RunID = runID
	fetchTo, tr, names, release, err := archiveFetcher(ctx, dest, vol.Name, opts.DryRun)
	if err != nil {
		finishRestore(ctx, s, opts.DryRun, runID, rep, err)
		return err
	}
	defer release()
	ar := &archiveRestore{
		store: s, fetchTo: fetchTo, tr: tr, names: names, vol: vol, dest: dest, volID: volID,
		placer: newRestorePlacer(vol, runID, targetInPlace, opts), dryRun: opts.DryRun,
	}
	runErr := ar.run(ctx, rep, opts.IncludeFromFile)
	finishRestore(ctx, s, opts.DryRun, runID, rep, runErr)
	return runErr
}

// archiveFetcher is how a restore reads dest's artifacts: through one
// read-only transport for the whole restore. A dry run only counts, so it
// gets a nil fetcher. release closes what it opened.
func archiveFetcher(ctx context.Context, dest *config.Destination, volume string, dryRun bool) (func(context.Context, string, string, int64) error, transport, namer, func(), error) {
	if dryRun {
		return nil, nil, namer{}, func() {}, nil
	}
	tr, names, err := openReadOnly(ctx, dest, volume)
	if err != nil {
		return nil, nil, namer{}, nil, err
	}
	fetch := func(ctx context.Context, name, localPath string, limit int64) error {
		f, err := os.OpenFile(localPath, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			return err
		}
		if err := copyOutPrefix(ctx, tr, name, f, limit); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}
	return fetch, tr, names, func() { _ = tr.Close() }, nil
}

// newRestorePlacer targets the volume's path, or --to. It preserves what
// it replaces only for an in-place restore that asked to (--in-place),
// mirroring the mirror layout's history contract.
func newRestorePlacer(vol *config.Volume, runID int64, targetInPlace bool, opts RestoreOptions) restorePlacer {
	target := vol.Path
	if opts.ToPath != "" {
		target = opts.ToPath
	}
	return restorePlacer{target: target, runID: runID, preserve: targetInPlace && opts.InPlace, landed: map[string]string{}}
}

// finishRestore writes a restore run's terminal state. A fatal error
// (nothing counted as an individual failure) is turned into a synthesised
// failed-file so the runs row carries the reason. An interrupted restore is
// recorded as failed, with the interrupt as the reason.
func finishRestore(ctx context.Context, s *store.Store, dryRun bool, runID int64, rep *Report, runErr error) {
	interrupted := ctx.Err()
	if runErr != nil && (rep.Transfer.Errors == 0 || interrupted != nil) {
		rep.Transfer.FatalError = true
		reason := FailedFile{Message: cmp.Or(interrupted, runErr).Error()}
		rep.Transfer.FailedFiles = slices.Insert(rep.Transfer.FailedFiles, 0, reason)
	}
	finishRun(context.WithoutCancel(ctx), s, dryRun, runID, rep)
}

// restoreContent is one content to restore and the volume-relative paths it
// must land at. A content can appear at several paths (dedup), so one fetch
// serves them all. Each path carries its own indexed mtime so the restored
// file is stamped back to what the index recorded — the same modtime the
// mirror pull preserves — keeping a follow-up `squirrel index` from seeing
// spurious drift.
type restoreContent struct {
	contentID int64
	blake3    []byte
	size      int64
	paths     []restorePath
}

// restorePath is one destination path for a content plus the mtime the
// index recorded for it.
type restorePath struct {
	rel     string
	mtimeNs int64
}

func (c restoreContent) firstPath() string { return c.paths[0].rel }

// packGroup batches every requested member of one pack so the pack is
// fetched once. members are sorted by byte offset before extraction.
type packGroup struct {
	key     []byte // pack_key (BLAKE3 of the compressed pack bytes)
	members []packMemberRestore
}

// packMemberRestore locates one content inside its pack's uncompressed tar.
type packMemberRestore struct {
	content restoreContent
	offset  int64
	length  int64
}

// run resolves the requested contents, splits them into standalone objects
// and pack members, and restores each — recording per-content outcomes on
// rep. It returns an error for a fatal problem (enumeration failure) or a
// summary when individual contents failed; the caller derives the run's
// terminal status from rep.Transfer.
func (ar *archiveRestore) run(ctx context.Context, rep *Report, includeFile string) error {
	contents, err := ar.resolveContents(ctx, includeFile)
	if err != nil {
		return err
	}
	wanted, err := ar.leaveOutHeld(ctx, rep, contents)
	if err != nil {
		return err
	}
	objects, packs, err := ar.classify(ctx, wanted)
	if err != nil {
		return err
	}
	for _, c := range objects {
		if ctx.Err() != nil {
			break
		}
		ar.restoreObject(ctx, rep, c)
	}
	for _, g := range packs {
		if ctx.Err() != nil {
			break
		}
		ar.restorePack(ctx, rep, g)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if rep.Transfer.Errors > 0 {
		return fmt.Errorf("restore of %q from %q: %d content item(s) failed", ar.vol.Name, ar.dest.Name, rep.Transfer.Errors)
	}
	return nil
}

// resolveContents lists the volume's restorable paths from the local index and
// folds them into one restoreContent per hash (dedup). When includeFile is
// set (a `--from <node>` origin filter the CLI materialised), only its paths
// are restored.
func (ar *archiveRestore) resolveContents(ctx context.Context, includeFile string) ([]restoreContent, error) {
	rows, err := ar.store.ListRestorableContent(ctx, ar.volID)
	if err != nil {
		return nil, fmt.Errorf("list restorable content for %q: %w", ar.vol.Name, err)
	}
	var include map[string]bool
	if includeFile != "" {
		if include, err = loadIncludeSet(includeFile); err != nil {
			return nil, err
		}
	}
	byContent := map[int64]int{} // content id -> index into out
	var out []restoreContent
	for _, r := range rows {
		if include != nil && !include[r.Path] {
			continue
		}
		if idx, ok := byContent[r.ContentID]; ok {
			out[idx].paths = append(out[idx].paths, restorePath{rel: r.Path, mtimeNs: r.MtimeNs})
			continue
		}
		byContent[r.ContentID] = len(out)
		out = append(out, restoreContent{contentID: r.ContentID, blake3: r.Blake3, size: r.SizeBytes, paths: []restorePath{{rel: r.Path, mtimeNs: r.MtimeNs}}})
	}
	return out, nil
}

// leaveOutHeld drops each path that already holds its content, counting it as
// already correct, and each content left with no path to restore.
func (ar *archiveRestore) leaveOutHeld(ctx context.Context, rep *Report, contents []restoreContent) ([]restoreContent, error) {
	var out []restoreContent
	for _, c := range contents {
		var wanted []restorePath
		for _, p := range c.paths {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if ar.placer.holds(p.rel, c.size, c.blake3) {
				rep.Transfer.Checked++
				continue
			}
			wanted = append(wanted, p)
		}
		if c.paths = wanted; len(wanted) > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}

// classify splits the resolved contents into standalone objects and
// per-pack member groups: GetPackMember places each content as a pack member
// or a per-hash object. Pack groups are returned sorted by key and their
// members sorted by offset so extraction streams the pack forward.
func (ar *archiveRestore) classify(ctx context.Context, contents []restoreContent) ([]restoreContent, []*packGroup, error) {
	var objects []restoreContent
	byPack := map[int64]*packGroup{}
	var held []string
	if sealed, ok := ar.tr.(sealedTransport); ok {
		held = sealed.keys.Fingerprints()
	}
	for _, c := range contents {
		m, err := ar.store.GetPackMember(ctx, c.contentID, ar.dest.Name, held...)
		if store.IsNotFound(err) {
			objects = append(objects, c)
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("locate content %s: %w", hex.EncodeToString(c.blake3), err)
		}
		own, err := ar.holdsOwnObject(ctx, c, m.PackID)
		if err != nil {
			return nil, nil, fmt.Errorf("locate content %s: %w", hex.EncodeToString(c.blake3), err)
		}
		if own {
			objects = append(objects, c)
			continue
		}
		g := byPack[m.PackID]
		if g == nil {
			pack, err := ar.store.GetPack(ctx, m.PackID)
			if err != nil {
				return nil, nil, fmt.Errorf("resolve pack %d for %s: %w", m.PackID, hex.EncodeToString(c.blake3), err)
			}
			g = &packGroup{key: pack.PackKey}
			byPack[m.PackID] = g
		}
		g.members = append(g.members, packMemberRestore{content: c, offset: m.ByteOffset, length: m.ByteLength})
	}
	return objects, sortedPackGroups(byPack), nil
}

// holdsOwnObject reports whether c is to be read from its own object
// although the index places it in a pack: the pack is one this destination
// records no upload of, as after a `destination reset`, and the object is at
// its name.
func (ar *archiveRestore) holdsOwnObject(ctx context.Context, c restoreContent, packID int64) (bool, error) {
	if ar.tr == nil {
		return false, nil
	}
	_, err := ar.store.GetRemotePack(ctx, packID, ar.dest.Name)
	if !store.IsNotFound(err) {
		return false, err
	}
	return present(ctx, ar.tr, objectName(ar.names, c.blake3))
}

// sortedPackGroups returns the groups keyed by pack id in a deterministic
// order (by pack key), each group's members sorted by ascending byte
// offset so a single forward pass over the decompressed pack reaches them
// in order.
func sortedPackGroups(byPack map[int64]*packGroup) []*packGroup {
	groups := make([]*packGroup, 0, len(byPack))
	for _, g := range byPack {
		slices.SortFunc(g.members, func(a, b packMemberRestore) int { return cmp.Compare(a.offset, b.offset) })
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b *packGroup) int { return bytes.Compare(a.key, b.key) })
	return groups
}

// restoreObject fetches one per-hash object, verifies its BLAKE3, and
// writes it to every path that references it. A fetch or verification
// failure is recorded per content and does not abort the restore.
func (ar *archiveRestore) restoreObject(ctx context.Context, rep *Report, c restoreContent) {
	if ar.dryRun {
		ar.countContent(rep, c)
		return
	}
	tmp, err := ar.fetch(ctx, objectName(ar.names, c.blake3), ar.objectLimit(c))
	defer func() { _ = os.Remove(tmp) }()
	if err != nil {
		recordRestoreFailure(rep, c.firstPath(), err)
		return
	}
	digest, err := hashLocalFile(tmp)
	if err != nil {
		recordRestoreFailure(rep, c.firstPath(), fmt.Errorf("re-hash object: %w", err))
		return
	}
	if !bytes.Equal(digest, c.blake3) {
		recordRestoreFailure(rep, c.firstPath(), fmt.Errorf("object hashes to %s, want %s", hex.EncodeToString(digest), hex.EncodeToString(c.blake3)))
		return
	}
	ar.place(ctx, rep, tmp, c)
}

// objectLimit is how much of c's object holds its content. An encrypted
// destination pads an object, and damage past the encrypted chunk the
// content ends in leaves the content whole.
func (ar *archiveRestore) objectLimit(c restoreContent) int64 {
	if ar.dest.Encrypted {
		return c.size
	}
	return -1
}

// restorePack fetches one pack once and extracts every requested member
// from the single decompressed stream. A download that broke off still
// yields the members that arrived whole.
func (ar *archiveRestore) restorePack(ctx context.Context, rep *Report, g *packGroup) {
	if ar.dryRun {
		for _, m := range g.members {
			ar.countContent(rep, m.content)
		}
		return
	}
	tmp, cut := ar.fetch(ctx, packName(ar.names, g.key), -1)
	defer func() { _ = os.Remove(tmp) }()
	ar.extractMembers(ctx, rep, tmp, g.members, cut)
}

// extractMembers streams the decompressed pack once, seeking to each
// member's data offset and reading its length, re-hashing before writing.
// A stream-level failure fails the remaining members, with cut as the reason
// when the download broke off; a per-member hash mismatch fails only that
// content and continues.
func (ar *archiveRestore) extractMembers(ctx context.Context, rep *Report, packTmp string, members []packMemberRestore, cut error) {
	f, err := os.Open(packTmp)
	if err != nil {
		ar.failMembers(rep, members, cmp.Or(cut, err))
		return
	}
	defer func() { _ = f.Close() }()
	zr, err := zstd.NewReader(f)
	if err != nil {
		ar.failMembers(rep, members, cmp.Or(cut, fmt.Errorf("open pack stream: %w", err)))
		return
	}
	defer zr.Close()
	var pos int64
	for i, m := range members {
		if ctx.Err() != nil {
			return
		}
		if m.offset < pos {
			ar.failMembers(rep, members[i:], fmt.Errorf("pack members overlap at offset %d", m.offset))
			return
		}
		if _, err := io.CopyN(io.Discard, zr, m.offset-pos); err != nil {
			ar.failMembers(rep, members[i:], cmp.Or(cut, fmt.Errorf("seek to pack member: %w", err)))
			return
		}
		memberTmp, digest, err := ar.readMember(zr, m.length)
		pos = m.offset + m.length
		if err != nil {
			if memberTmp != "" {
				_ = os.Remove(memberTmp)
			}
			ar.failMembers(rep, members[i:], cmp.Or(cut, err))
			return
		}
		if !bytes.Equal(digest, m.content.blake3) {
			_ = os.Remove(memberTmp)
			recordRestoreFailure(rep, m.content.firstPath(), fmt.Errorf("pack member hashes to %s, want %s", hex.EncodeToString(digest), hex.EncodeToString(m.content.blake3)))
			continue
		}
		ar.place(ctx, rep, memberTmp, m.content)
		_ = os.Remove(memberTmp)
	}
}

// readMember copies length bytes off the decompressed pack stream into a
// temp file, returning its path and the BLAKE3 of the bytes. The temp path
// is returned even on a short read so the caller can remove it.
func (ar *archiveRestore) readMember(r io.Reader, length int64) (string, []byte, error) {
	tmp, err := os.CreateTemp("", "squirrel-restore-member-*")
	if err != nil {
		return "", nil, fmt.Errorf("stage pack member: %w", err)
	}
	h := blake3.New()
	n, err := io.CopyN(io.MultiWriter(tmp, h), r, length)
	closeErr := tmp.Close()
	if err != nil {
		return tmp.Name(), nil, fmt.Errorf("read pack member: %w", err)
	}
	if closeErr != nil {
		return tmp.Name(), nil, fmt.Errorf("close pack member: %w", closeErr)
	}
	if n != length {
		return tmp.Name(), nil, fmt.Errorf("pack member short read: got %d, want %d", n, length)
	}
	return tmp.Name(), h.Sum(nil), nil
}

// fetch pulls one destination-root subpath (objects/<hash> or
// packs/<key>) to a local temp file through the same read path the push
// writes through, and returns the temp path, also beside an error. The
// caller removes it.
func (ar *archiveRestore) fetch(ctx context.Context, subpath string, limit int64) (string, error) {
	tmp, err := os.CreateTemp("", "squirrel-restore-*")
	if err != nil {
		return "", fmt.Errorf("stage download: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("stage download: %w", err)
	}
	if err := ar.fetchTo(ctx, subpath, tmp.Name(), limit); err != nil {
		return tmp.Name(), fmt.Errorf("fetch %s: %w", subpath, err)
	}
	return tmp.Name(), nil
}

// place writes the verified content at srcTmp to each of its paths under
// the target directory, counting the files landed. A per-path write
// failure is recorded and does not stop the others.
func (ar *archiveRestore) place(ctx context.Context, rep *Report, srcTmp string, c restoreContent) {
	for i, p := range c.paths {
		if i > 0 && ctx.Err() != nil {
			return
		}
		if err := ar.writeOne(p, srcTmp, c.blake3); err != nil {
			recordRestoreFailure(rep, p.rel, err)
			continue
		}
		rep.Transfer.Transferred++
		rep.Transfer.Bytes += c.size
	}
}

// writeOne places the bytes at srcTmp at p, re-checked against want and
// stamped with the index-recorded mtime.
func (ar *archiveRestore) writeOne(p restorePath, srcTmp string, want []byte) error {
	f, err := os.Open(srcTmp)
	if err != nil {
		return fmt.Errorf("open restored bytes: %w", err)
	}
	defer func() { _ = f.Close() }()
	_, err = ar.placer.place(p.rel, f, want, time.Unix(0, p.mtimeNs))
	return err
}

// countContent tallies the files (and bytes) a content would restore,
// used by the dry-run preview.
func (ar *archiveRestore) countContent(rep *Report, c restoreContent) {
	rep.Transfer.Transferred += int64(len(c.paths))
	rep.Transfer.Bytes += c.size * int64(len(c.paths))
}

// recordRestoreFailure counts one failed restore item and captures its
// message (capped).
func recordRestoreFailure(rep *Report, object string, err error) {
	rep.Transfer.Errors++
	if int64(len(rep.Transfer.FailedFiles)) < maxFailedFiles {
		rep.Transfer.FailedFiles = append(rep.Transfer.FailedFiles, FailedFile{Object: object, Message: err.Error()})
	}
}

// failMembers records the same failure against every member's first path —
// used when a whole pack could not be fetched or its stream broke.
func (ar *archiveRestore) failMembers(rep *Report, members []packMemberRestore, err error) {
	for _, m := range members {
		recordRestoreFailure(rep, m.content.firstPath(), err)
	}
}

// loadIncludeSet reads the newline-delimited path listing the CLI wrote for
// a `--from <node>` restore into a set. Paths are passed verbatim (raw),
// matching how writeRestorePathFilter emitted them.
func loadIncludeSet(pathname string) (map[string]bool, error) {
	f, err := os.Open(pathname)
	if err != nil {
		return nil, fmt.Errorf("open include list: %w", err)
	}
	defer func() { _ = f.Close() }()
	set := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if line := sc.Text(); line != "" {
			set[line] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read include list: %w", err)
	}
	return set, nil
}
