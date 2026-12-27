package sync

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/store"
)

// The packed destination layout is an append-only store: content objects,
// packs and the manifest segments that map paths onto them. It has no
// mirrored user tree — every byte under the destination root is
// squirrel-written.
const (
	// ObjectsDirName holds one immutable object per BLAKE3 content hash at
	// the destination root: objects/<lowercase hex>, raw file bytes. The
	// directory is destination-global — shared by every volume, matching
	// remote_objects' (content, destination) key — so duplicated content
	// across volumes uploads once. An object is uploaded once and never
	// moved, overwritten, or deleted.
	ObjectsDirName = "objects"
	// ManifestDirName holds one immutable manifest segment per sync run, per
	// volume: <volume>/index/run-<run id>, the JSONL path-level delta of that
	// run (see ManifestEntry). Replaying a volume's segments in run-id order
	// reconstructs its full path→content mapping with no SQLite required.
	// Distinct from IndexDirName, the dot-directory the snapshot ride-along
	// writes.
	ManifestDirName = "index"
)

// ManifestEntry is one line of a manifest segment: a single path-level
// state change, JSON-encoded with exactly these fields in this order,
// one object per line (JSONL), lines sorted by (path, status).
//
//	{"path":"2024/cat.jpg","blake3":"<64 hex chars>","status":"present","size_bytes":123,"mtime_ns":456}
//
// status is one of present, superseded, missing, offloaded. To replay a
// segment log: process segments in ascending run id; for each line with
// status present, missing, or offloaded, set the path's current
// (content, status) — the bytes for a present or offloaded path live at
// objects/<blake3>; a missing path's content is known but was lost at
// the origin. Lines with status superseded are history only (the
// outgoing content of a path that changed) and update no mapping. The
// format is stable so a small external script can recover data from the
// destination without squirrel.
type ManifestEntry struct {
	Path      string `json:"path"`
	Blake3    string `json:"blake3"`
	Status    string `json:"status"`
	SizeBytes int64  `json:"size_bytes"`
	MtimeNs   int64  `json:"mtime_ns"`
}

// encodeManifestSegment renders the delta as JSONL. The input order
// (path, status — as ListPathDeltaSince returns it) is preserved, so
// identical deltas encode byte-for-byte identically. An empty delta
// encodes to an empty segment; the segment still uploads so every
// successful run leaves its landing evidence.
func encodeManifestSegment(delta []store.PathDelta) ([]byte, error) {
	var out []byte
	for _, d := range delta {
		line, err := json.Marshal(ManifestEntry{
			Path:      d.Path,
			Blake3:    hex.EncodeToString(d.Blake3),
			Status:    d.Status,
			SizeBytes: d.SizeBytes,
			MtimeNs:   d.MtimeNs,
		})
		if err != nil {
			return nil, fmt.Errorf("encode manifest entry for %s: %w", d.Path, err)
		}
		out = append(out, line...)
		out = append(out, '\n')
	}
	return out, nil
}

// objectUploads is the object side of a content push: the planned content
// the destination has no upload record for, and how many planned contents
// it already records (as a per-hash object or a pack member).
type objectUploads struct {
	needed   []store.PathDelta
	recorded int64
}

// preview counts the split uploadObjects would record: needed content as
// Transferred + Bytes, recorded content as Checked.
func (o objectUploads) preview(rep *Report) {
	rep.Transfer.Checked += o.recorded
	for _, d := range o.needed {
		rep.Transfer.Transferred++
		rep.Transfer.Bytes += d.SizeBytes
	}
}

// uploadObjects lands every planned content object, the files at or above
// the pack threshold that the destination has no upload record for. Counters
// land on rep.Transfer: Transferred = objects uploaded, Checked =
// objects skipped as already recorded, Errors/FailedFiles = per-object
// failures. Per-object failures don't stop the loop — every object that
// lands now is recorded and saves work on the retry — but any failure
// fails the run before the segment is written.
//
// A source whose bytes drifted from the indexed hash is refused without a
// remote_objects row (errContentDrift): it is surfaced as a warning and
// fails the run, so the segment is not written and the watermark does not
// advance. The next run recomputes the same delta and re-offers the
// object, letting the honest bytes land once they are restored — without
// the drifted bytes ever being recorded under the hash.
func (h *packedHandler) uploadObjects(ctx context.Context, rep *Report, runID int64, ops objectUploads) error {
	rep.Transfer.Checked += ops.recorded
	var pending, drifted int
	for _, batch := range batches(ops.needed, func(d store.PathDelta) int64 { return d.SizeBytes }) {
		if err := ctx.Err(); err != nil {
			return err
		}
		results := h.uploadBatch(ctx, runID, batch)
		for i, res := range results {
			d := batch[i]
			switch {
			case errors.Is(res.err, errContentDrift):
				drifted++
				rep.Warnings = append(rep.Warnings, res.err.Error())
				continue
			case res.err != nil:
				rep.Transfer.Errors++
				if int64(len(rep.Transfer.FailedFiles)) < maxFailedFiles {
					rep.Transfer.FailedFiles = append(rep.Transfer.FailedFiles,
						FailedFile{Object: d.Path, Message: res.err.Error()})
				}
				continue
			case res.fingerprint != nil:
				rep.Fingerprints++
			default:
				pending++
			}
			rep.Transfer.Transferred++
			rep.Transfer.Bytes += d.SizeBytes
		}
		if slices.ContainsFunc(results, func(r artifactResult) bool { return errors.Is(r.err, errTransportStalled) }) {
			break
		}
	}
	h.art.warnUnfingerprinted(rep, ObjectsDirName, pending)
	if rep.Transfer.Errors > 0 {
		return fmt.Errorf("%d object(s) failed to land on %q; the manifest segment for run %d was not written and the durability vector did not advance", rep.Transfer.Errors, h.dest.Name, runID)
	}
	if drifted > 0 {
		return fmt.Errorf("%d object(s) on %q were refused for drifting from their indexed hash; re-index the volume and sync again — the manifest segment for run %d was not written and the durability vector did not advance", drifted, h.dest.Name, runID)
	}
	return nil
}

// plannedUploads selects the delta rows that need a content object —
// status present, the bytes are on local disk — deduplicated to one
// source path per content hash. Delta order is deterministic, so so is
// the chosen source path.
func plannedUploads(delta []store.PathDelta) []store.PathDelta {
	seen := make(map[int64]bool, len(delta))
	var out []store.PathDelta
	for _, d := range delta {
		if d.Status != store.StatusPresent || seen[d.ContentID] {
			continue
		}
		seen[d.ContentID] = true
		out = append(out, d)
	}
	return out
}

// errContentDrift marks a source file whose bytes no longer match the
// content hash the index bound them to. The upload path raises it instead
// of recording an object; uploadObjects turns it into a warning and fails
// the run so the watermark holds and the object is re-offered next run.
var errContentDrift = errors.New("source content drifted from its indexed hash")

// uploadBatch lands one batch of content objects and records each upload
// that landed, with its fingerprint when the landing already confirmed
// one. It guards the store's invariant — the bytes stored under
// a hash must be the bytes that produced it: the artifact store refuses a
// source that no longer hashes to the indexed hash (errContentDrift),
// catching a size+mtime-preserving in-place edit that a metadata stat
// would pass. An upload is recorded only once the store returned its
// landing confirmed and durable, so a recorded hash is always a confirmed
// one; a crash in between lands the same bytes again on the next run.
func (h *packedHandler) uploadBatch(ctx context.Context, runID int64, batch []store.PathDelta) []artifactResult {
	names, err := h.art.naming(ctx)
	if err != nil {
		return failedResults(len(batch), err)
	}
	items := make([]artifactPut, len(batch))
	for i, d := range batch {
		items[i] = artifactPut{name: objectName(names, d.Blake3), src: filepath.Join(h.vol.Path, filepath.FromSlash(d.Path)), size: d.SizeBytes, sum: d.Blake3, pad: true}
	}
	results := h.art.putAll(ctx, runID, items)
	for i, d := range batch {
		res := &results[i]
		if errors.Is(res.err, errContentDrift) {
			res.err = fmt.Errorf("%s: %w — run `squirrel index %s` and sync again", d.Path, res.err, h.vol.Name)
		}
		if res.err == nil {
			res.err = h.recordObject(ctx, runID, d, res.landed)
		}
	}
	return results
}

// recordObject records the upload of d's content as it landed.
func (h *packedHandler) recordObject(ctx context.Context, runID int64, d store.PathDelta, got landed) error {
	obj := store.RemoteObject{ContentID: d.ContentID, Destination: h.dest.Name, UploadedRunID: runID, KeyFingerprints: got.keys}
	if cs := got.fingerprint; cs != nil {
		obj.ChecksumAlgo = sql.NullString{String: cs.Algo, Valid: true}
		obj.Checksum = sql.NullString{String: cs.Value, Valid: true}
		obj.VerifiedAtNs = sql.NullInt64{Int64: store.NowNs(), Valid: true}
	}
	if err := h.store.InsertRemoteObject(ctx, obj); err != nil {
		return fmt.Errorf("record upload of %s: %w", hex.EncodeToString(d.Blake3), err)
	}
	return nil
}

// hashLocalFile streams the file at path through BLAKE3 and returns the
// raw 32-byte digest, the same hash the indexer binds content under.
func hashLocalFile(path string) ([]byte, error) {
	return hashLocalPrefix(path, math.MaxInt64)
}

// hashLocalPrefix is the BLAKE3 of the first size bytes of the file at path, or
// of the whole of a shorter one.
func hashLocalPrefix(path string, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := blake3.New()
	if _, err := io.Copy(h, io.LimitReader(f, size)); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// uploadSegment writes the run's manifest segment and confirms it
// landed at the expected size. Every run uploads one — an unchanged
// volume yields an empty segment — so each successful run leaves the
// landing evidence the next watermark check looks for.
func (h *packedHandler) uploadSegment(ctx context.Context, delta []store.PathDelta, runID int64) error {
	body, err := encodeManifestSegment(delta)
	if err != nil {
		return err
	}
	names, err := h.art.naming(ctx)
	if err != nil {
		return err
	}
	return putBytes(ctx, h.art, runID, segmentName(names, h.vol.Name, runID), body, "manifest segment")
}

// objectName is one content object under the destination-root objects/
// directory. The basename is namer.object's.
func objectName(names namer, contentHash []byte) string {
	return path.Join(ObjectsDirName, names.object(contentHash))
}

// segmentName is one run's manifest segment under the destination's
// per-volume index/ directory. The run id stays in clear: replaying the
// segments in run order is what recovers a volume without squirrel, and
// that ordering has to survive without the naming key.
func segmentName(names namer, volume string, runID int64) string {
	return path.Join(names.volumeDir(volume), ManifestDirName, "run-"+strconv.FormatInt(runID, 10))
}
