package sync

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// PacksDirName holds the packed layout's tar.zst packs and the per-run
// placement maps at the destination root: packs/<pack-key hex> is one
// immutable pack (raw compressed bytes), packs/map-<run id> the run's
// placement map (see PlacementEntry). Like objects/, the directory is
// destination-global — packs are addressed by the BLAKE3 of their compressed
// bytes, so an identical pack assembled from an identical content set names
// the same file — and run ids are globally unique, so a map name never
// collides across volumes.
const PacksDirName = "packs"

// packMapPrefix names a run's placement map under PacksDirName.
const packMapPrefix = "map-"

// PlacementEntry is one line of a placement map: where a single packed
// content lives inside its pack's uncompressed tar. JSON-encoded
// with exactly these fields in this order, one object per line (JSONL).
//
//	{"blake3":"<64 hex>","pack":"<64 hex>","offset":512,"length":123}
//
// A run's map lists every packed content its segment names as present, and
// every member of each pack recorded by a run that no successful sync of that
// run's volume has followed. Replaying a volume's manifest segments
// (path→blake3) together with every placement map (blake3→pack, offset,
// length; the highest run id wins) reconstructs path → hash → (pack, offset,
// length): decompress packs/<pack> with stock zstd, then the member's bytes
// are the offset..offset+length slice of the uncompressed tar (equivalently,
// the tar member named <blake3>). The format is stable so a small external
// script can recover data from the destination without squirrel.
type PlacementEntry struct {
	Blake3 string `json:"blake3"`
	Pack   string `json:"pack"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
}

// encodePlacementMap renders placements as JSONL in the given order. No
// placements encode to an empty map; the map still uploads so every
// successful run leaves the landing evidence the next watermark check
// looks for.
func encodePlacementMap(placements []PlacementEntry) ([]byte, error) {
	var out []byte
	for _, p := range placements {
		line, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("encode placement entry for %s: %w", p.Blake3, err)
		}
		out = append(out, line...)
		out = append(out, '\n')
	}
	return out, nil
}

// PackPreview reports the pack side of a packed --dry-run push: the
// content that would be bundled into packs rather than uploaded as
// per-hash objects. It is populated only by a packed dry-run; zero-valued
// for every other push (a real packed push leaves it zero, reporting only
// through Transfer).
//
// Bytes is the uncompressed member total — the compressed pack size is
// unknown until a pack is assembled, which a dry-run must not do — and
// Packs is an estimate of the resulting pack count from the same size-band
// walk buildOnePack uses, run over uncompressed sizes. It is an estimate,
// not a bound, and can be wrong in either direction: compression shrinks
// the packed output (fewer packs), while the PAX tar headers, block
// padding, and zstd framing a pack adds over many small members can push
// the real output past the uncompressed total (more packs). SizeBand
// echoes the destination's pack_size, the target compressed pack size.
type PackPreview struct {
	Contents int64 // members that would be newly packed
	Bytes    int64 // their total uncompressed bytes
	Packs    int64 // estimated pack count from the uncompressed size-band walk
	SizeBand int64 // destination pack_size (target compressed pack size)
}

// packedHandler pushes a volume to a packed destination. Content at or above
// dest.PackThreshold lands as an object of its own; content below it is
// bundled into immutable tar.zst packs. Each object and pack is recorded as
// it lands. Each run writes a placement map locating packed content plus a
// per-volume manifest segment, so the two together recover path → hash →
// bytes with no SQLite.
//
// Durability: this handler uploads objects and packs, records each with the
// fingerprint its landing confirmed, and advances the destination durability
// vector: as fingerprint-verified once every content of the pair is
// fingerprint-verified, and as presence+size until then (see advanceMethod).
// The offload gate certifies a packed content through its pack's verified
// remote_packs row, and a large one through its object's remote_objects row.
type packedHandler struct {
	store *store.Store
	vol   *config.Volume
	dest  *config.Destination
	art   *artifactStore
}

func (h *packedHandler) TargetName() string { return h.dest.Name }

func (h *packedHandler) sealed() {}

func (h *packedHandler) shelf(runID int64) *snapshotShelf { return h.art.shelf(runID) }

func (h *packedHandler) markers(ctx context.Context, rep *Report, volumeID int64, opts Options) error {
	return h.art.gateOnMarker(ctx, rep, volumeID, opts)
}

func (h *packedHandler) rootEmpty(ctx context.Context) (bool, error) { return h.art.rootEmpty(ctx) }

// firstPush lets a packed layout start over whatever the destination holds:
// an artifact already at its name is confirmed and adopted, never replaced.
func (h *packedHandler) firstPush(context.Context, int64) error { return nil }

func (h *packedHandler) reconcile(ctx context.Context, rep *Report, _, runID int64) error {
	return h.art.reconcile(ctx, rep, runID)
}

func (h *packedHandler) Push(ctx context.Context, opts Options) (Report, error) {
	defer h.art.close()
	if h.vol.Name == ObjectsDirName || h.vol.Name == PacksDirName {
		rep := Report{Volume: h.vol.Name, Destination: h.dest.Name}
		rep.Verification.Method = VerifyMethodPresenceSize
		return rep, fmt.Errorf("volume %q: the name collides with the destination-root %s/ directory of packed destination %q — rename the volume or use a mirrored destination", h.vol.Name, h.vol.Name, h.dest.Name)
	}
	return pushThrough(ctx, pushTarget{store: h.store, vol: h.vol, dest: h.dest}, h, opts)
}

// packedOps is the packed translation of a plan: the large content routed
// to per-hash objects, with the count of contents the destination already
// records, and the small content still to be packed (hash-sorted, so
// assembly is deterministic).
type packedOps struct {
	objects  objectUploads
	members  []store.PathDelta
	packSize int64
	// beyondDelta counts the planned contents that only the destination's
	// missing records put in the plan.
	beyondDelta int64
}

// preview reports the object side on rep.Transfer and the pack side on
// rep.PackPreview.
func (o *packedOps) preview(rep *Report) {
	o.objects.preview(rep)
	rep.PackPreview = previewPacks(o.members, o.packSize)
}

// previewPacks summarises the small (pack-routed) content without
// assembling a pack. small is already hash-sorted, so the size-band walk
// mirrors buildOnePack's — accumulate members until the running total
// reaches packSize, then close a pack — but over uncompressed sizes,
// yielding an estimated (not bounded) pack count (see PackPreview).
func previewPacks(small []store.PathDelta, packSize int64) PackPreview {
	p := PackPreview{SizeBand: packSize}
	for i := 0; i < len(small); {
		var packBytes int64
		for i < len(small) {
			packBytes += small[i].SizeBytes
			p.Contents++
			p.Bytes += small[i].SizeBytes
			i++
			if packBytes >= packSize {
				break
			}
		}
		p.Packs++
	}
	return p
}

// translate plans every present content of the volume the destination has no
// record of, in the delta or not, and routes it by dest.PackThreshold (see
// routeBySize). The delta's other present contents count as recorded.
func (h *packedHandler) translate(ctx context.Context, p pushPlan) (*packedOps, error) {
	missing, err := h.store.ListContentMissingOnDestination(ctx, p.volumeID, h.dest.Name)
	if err != nil {
		return nil, fmt.Errorf("list content missing on %q: %w", h.dest.Name, err)
	}
	planned := plannedUploads(missing)
	large, small := h.routeBySize(planned)
	inDelta := len(plannedUploads(p.delta))
	inEither := len(plannedUploads(slices.Concat(p.delta, missing)))
	return &packedOps{
		objects:     objectUploads{needed: large, recorded: int64(inEither - len(planned))},
		members:     small,
		packSize:    h.dest.PackSize,
		beyondDelta: int64(inEither - inDelta),
	}, nil
}

// checkRecords looks at the root for every object and pack recorded on the
// destination, at the size the record gives it there (see rootFile). A root
// that lacks one the volume relies on is another root, or was wiped or
// damaged.
func (h *packedHandler) checkRecords(ctx context.Context, rep *Report, volumeID, runID int64) error {
	lacking, odd, err := h.lackingUploads(ctx, volumeID)
	if err != nil {
		return err
	}
	var withdrawErr error
	if runID != 0 {
		withdrawErr = h.withdrawUnderAlarm(ctx, rep, runID, lacking)
	}
	return errors.Join(h.refuseLacking(lacking, odd), withdrawErr)
}

// lackingUploads lists the records whose object or pack the root does not
// hold, and names one that is there at another size.
func (h *packedHandler) lackingUploads(ctx context.Context, volumeID int64) (lacking []store.RecordedUpload, odd string, err error) {
	recorded, err := h.store.ListRecordedUploads(ctx, volumeID, h.dest.Name)
	if err != nil || len(recorded) == 0 {
		return nil, "", err
	}
	objects, err := h.fileSizes(ctx, ObjectsDirName)
	if err != nil {
		return nil, "", err
	}
	packs, err := h.fileSizes(ctx, PacksDirName)
	if err != nil {
		return nil, "", err
	}
	lacking = slices.DeleteFunc(recorded, func(r store.RecordedUpload) bool {
		held := objects
		if r.PackID != 0 {
			held = packs
		}
		name, size := h.rootFile(r)
		got, ok := held[path.Base(name)]
		if ok && got != size {
			odd = name
		}
		return ok && got == size
	})
	return lacking, odd, nil
}

// rootFile is the name under the root of the object or pack r records, and
// the size it has there. It takes the names of the open root.
func (h *packedHandler) rootFile(r store.RecordedUpload) (string, int64) {
	return rootFile(h.art.names, h.dest.Encrypted, r.PackID != 0, r.Key, r.Size)
}

// rootFile is the name under a root, and the size there, of the object or pack
// that key names, size bytes before any encryption.
func rootFile(names namer, encrypted, pack bool, key []byte, size int64) (string, int64) {
	name := objectName(names, key)
	if pack {
		name = packName(names, key)
	}
	switch {
	case !encrypted:
		return name, size
	case pack:
		return name, sealedSize(size)
	}
	return name, sealedSize(paddedSize(size))
}

// withdrawUnderAlarm withdraws the proofs of the lacking records with the
// alarm latched. It raises first, so that a push that dies in between leaves
// the alarm, and again afterwards, for a verify pass that found no proof
// withdrawn yet and cleared it.
func (h *packedHandler) withdrawUnderAlarm(ctx context.Context, rep *Report, runID int64, lacking []store.RecordedUpload) error {
	if err := h.alarmForLost(ctx, rep, runID, lacking); err != nil {
		return err
	}
	return errors.Join(h.withdrawProof(ctx, lacking), h.alarmForLost(ctx, &Report{}, runID, lacking))
}

// alarmForLost latches the alarm for every verified object or pack the root
// lacks, and names one affected file. withdrawProof takes that verification
// next and a push counts a recorded artifact as sent, so the alarm stays until
// a clean verify or an acknowledgement.
func (h *packedHandler) alarmForLost(ctx context.Context, rep *Report, runID int64, lacking []store.RecordedUpload) error {
	lost := slices.DeleteFunc(slices.Clone(lacking), func(r store.RecordedUpload) bool {
		return !r.Verified
	})
	if len(lost) == 0 {
		return nil
	}
	raised, err := h.store.RaiseDestinationAlarm(ctx, h.dest.Name, store.AlarmKindVerifyMismatch, "recorded objects or packs missing or changed", runID)
	if err != nil {
		return err
	}
	rows, err := h.store.GetByBlake3(ctx, lost[0].Blake3)
	if err != nil {
		return err
	}
	name, _ := h.rootFile(lost[0])
	if len(rows) > 0 {
		row := rows[max(slices.IndexFunc(rows, func(f store.FileWithVolume) bool { return f.Volume.Name == h.vol.Name }), 0)]
		name = path.Join(row.Volume.Name, row.File.Path)
	}
	msg := fmt.Sprintf("destination %q lost its copy of %d content(s), such as %q: gone from the root or changed there", h.dest.Name, len(lost), name)
	if raised {
		msg += "; " + nowInAlarm(h.dest.Name)
	}
	rep.Warnings = append(rep.Warnings, msg)
	return nil
}

// withdrawProof does for the lacking records what a verify pass does for the
// artifacts it finds missing, through a pass that reports nothing.
func (h *packedHandler) withdrawProof(ctx context.Context, lacking []store.RecordedUpload) error {
	pass := &packedPass{s: h.store, dest: h.dest, lostIn: map[int64]bool{}}
	done := map[string]bool{}
	var err error
	for _, r := range lacking {
		name, _ := h.rootFile(r)
		if done[name] {
			continue
		}
		done[name] = true
		if r.PackID != 0 {
			err = pass.losePack(ctx, store.RemotePackRecord{RemotePack: store.RemotePack{PackID: r.PackID}})
		} else {
			err = pass.loseObject(ctx, store.RemoteObjectRecord{RemoteObject: store.RemoteObject{ContentID: r.ContentID}})
		}
		if err != nil {
			break
		}
	}
	return errors.Join(err, demoteVolumes(ctx, h.store, h.dest.Name, pass.lostIn))
}

func (h *packedHandler) refuseLacking(lacking []store.RecordedUpload, odd string) error {
	files := map[int64]int64{}
	var first string
	for _, r := range lacking {
		if r.Files == 0 {
			continue
		}
		files[r.ContentID] = r.Files
		if first == "" {
			first, _ = h.rootFile(r)
		}
	}
	if len(files) == 0 {
		return nil
	}
	var total int64
	for _, n := range files {
		total += n
	}
	var aside string
	if odd != "" {
		aside = fmt.Sprintf(" A file at another size than recorded is never replaced, so move it away first, keeping it: %s is one.", h.art.where(odd))
	}
	if h.dest.Encrypted {
		aside += " " + encryptedIsNewAdvice + "."
	}
	return fmt.Errorf("destination %q: the root at %s lacks %d file(s) squirrel records uploading there, the first in %s, so it is another root, or was wiped or damaged. Put the right root or the missing files back, then run `squirrel verify %s`. Otherwise run `squirrel destination reset %s`, which names the offloaded files to restore first, with the commands; then sync each volume with `--init`.%s: %w",
		h.dest.Name, h.art.where("."), total, first, h.dest.Name, h.dest.Name, aside, ErrRefused)
}

// fileSizes lists the files of a destination-root directory with their
// sizes; a root or directory that is not there holds none.
func (h *packedHandler) fileSizes(ctx context.Context, dir string) (map[string]int64, error) {
	var entries []entry
	tr, err := h.art.root(ctx, 0)
	if err == nil {
		_, err = tr.Stat(ctx, dir)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		entries, err = tr.List(ctx, dir)
	}
	if err != nil {
		return nil, fmt.Errorf("destination %q: list %s/: %w", h.dest.Name, dir, err)
	}
	sizes := make(map[string]int64, len(entries))
	for _, e := range entries {
		if e.kind == kindFile {
			sizes[e.name] = e.size
		}
	}
	return sizes, nil
}

// execute lands the large content as objects, then assembles and uploads
// the small content's packs, recording each as it lands.
func (h *packedHandler) execute(ctx context.Context, rep *Report, runID int64, ops *packedOps) error {
	rep.Changed = knownChanged(rep.Changed.Int64 + ops.beyondDelta)
	if err := h.uploadObjects(ctx, rep, runID, ops.objects); err != nil {
		return err
	}
	return h.uploadPacks(ctx, rep, runID, ops.members)
}

// seal writes the placement map (the layout's landing evidence) and the
// manifest segment.
func (h *packedHandler) seal(ctx context.Context, _ *Report, runID int64, p pushPlan, _ *packedOps) error {
	placements, err := h.mapPlacements(ctx, p.delta)
	if err != nil {
		return err
	}
	if err := h.uploadPlacementMap(ctx, placements, runID); err != nil {
		return err
	}
	return h.uploadSegment(ctx, p.delta, runID)
}

// mapPlacements is what this run's placement map lists, read from the
// records of the packs on the destination (see store.ListMapPlacements),
// so a pack an earlier, failed run landed gets its lines too.
func (h *packedHandler) mapPlacements(ctx context.Context, delta []store.PathDelta) ([]PlacementEntry, error) {
	var named []int64
	for _, d := range plannedUploads(delta) {
		named = append(named, d.ContentID)
	}
	recorded, err := h.store.ListMapPlacements(ctx, h.dest.Name, named)
	if err != nil {
		return nil, fmt.Errorf("list placements on %q: %w", h.dest.Name, err)
	}
	out := make([]PlacementEntry, len(recorded))
	for i, r := range recorded {
		out[i] = PlacementEntry{
			Blake3: hex.EncodeToString(r.Blake3),
			Pack:   hex.EncodeToString(r.PackKey),
			Offset: r.ByteOffset,
			Length: r.ByteLength,
		}
	}
	return out, nil
}

// advanceMethod closes the durability seam: the vector advances as
// fingerprint-verified only once the whole (volume, destination) pair has
// nothing pending, and as presence+size otherwise. That whole-state check is
// CountVolumeContentsPendingFingerprint, which covers packs and per-hash
// objects, the two artifacts that carry content bytes. With presence+size the
// offload gate reads each file's own fingerprint here, and a peer, which
// holds none of them, refuses.
//
// The placement map and manifest segment are deliberately NOT in that
// pending set: they are re-derivable squirrel-written metadata that carry
// no recorded fingerprint, and seal confirmed both landed before this
// runs.
//
// Gating on the whole pending set rather than this run's writes is the
// friction-log F13 fix: a run that packs nothing no longer advances
// vacuously past an earlier still-pending pack.
//
// The components already recorded are demoted too: the advance rewrites only
// the origins with a present file, and never lowers a run.
func (h *packedHandler) advanceMethod(ctx context.Context, rep *Report, p pushPlan) (string, error) {
	pending, err := h.store.CountVolumeContentsPendingFingerprint(ctx, p.volumeID, h.dest.Name)
	if err != nil {
		return "", fmt.Errorf("count pending fingerprints for %s: %w", h.dest.Name, err)
	}
	if pending == 0 {
		return store.VerifyMethodFingerprint, nil
	}
	if err := h.store.DemoteFingerprintVerifiedVector(ctx, p.volumeID, h.dest.Name); err != nil {
		return "", err
	}
	rep.Warnings = append(rep.Warnings, fmt.Sprintf("destination %q: %d content(s) have no confirmed fingerprint, deleted and offloaded files counted; the durability evidence advanced as presence+size, so offload here frees only files with a fingerprint of their own", h.dest.Name, pending))
	return store.VerifyMethodPresenceSize, nil
}

// landed reports whether runID's placement map is at the destination.
// Every successful packed run uploads one (empty when no small content was
// new), so its absence means the recorded history belongs to a different
// layout or a wiped root.
func (h *packedHandler) landed(ctx context.Context, runID int64) (bool, error) {
	return h.art.exists(ctx, mapName(runID))
}

func (h *packedHandler) foreignHistory(runID int64) error {
	return fmt.Errorf("destination %q: the last successful sync (run %d) left no pack placement map at %s, so it is another root, was wiped, or its history is not packed (a mirror or content-addressed root). Put the right root and layout or the missing files back, then run `squirrel verify %s`. Otherwise declare a new destination for the packed layout, or start this one over: run `squirrel destination reset %s`, which names the offloaded files to restore first, with the commands; then point it at a fresh root or move the files at its root away, and sync each volume with `--init`: %w", h.dest.Name, runID, h.art.where(mapName(runID)), h.dest.Name, h.dest.Name, ErrRefused)
}

// routeBySize splits the planned uploads by dest.PackThreshold: content at
// or above it becomes a per-hash object (large), content below it a pack
// member (small). small is returned sorted by hash so pack assembly is
// deterministic.
func (h *packedHandler) routeBySize(planned []store.PathDelta) (large, small []store.PathDelta) {
	for _, d := range planned {
		if d.SizeBytes >= h.dest.PackThreshold {
			large = append(large, d)
		} else {
			small = append(small, d)
		}
	}
	slices.SortFunc(small, func(a, b store.PathDelta) int {
		return bytes.Compare(a.Blake3, b.Blake3)
	})
	return large, small
}

// uploadPacks bundles the sorted small content into tar.zst packs, staging,
// uploading and recording one pack at a time so memory and disk stay
// bounded regardless of corpus size. A push that fails keeps every pack it
// recorded, and the next one sends the rest.
func (h *packedHandler) uploadPacks(ctx context.Context, rep *Report, runID int64, small []store.PathDelta) error {
	level := zstdEncoderLevel(h.dest.ZstdLevel)
	var pending int
	defer func() { h.art.warnUnfingerprinted(rep, PacksDirName, pending) }()
	for i := 0; i < len(small); {
		pack, next, err := h.buildOnePack(small, i, level)
		if err != nil {
			return err
		}
		i = next
		got, err := h.uploadPack(ctx, runID, pack)
		if err != nil {
			return err
		}
		rep.Transfer.Transferred++
		rep.Transfer.Bytes += pack.compressedSize
		if err := h.recordPack(ctx, runID, pack, got); err != nil {
			return err
		}
		if got.fingerprint != nil {
			rep.Fingerprints++
		} else {
			pending++
		}
	}
	return nil
}

// recordPack records a pack whose landing is confirmed, with the
// fingerprint that confirmation gave. Without one the pack stays pending
// (checksum NULL).
func (h *packedHandler) recordPack(ctx context.Context, runID int64, pack assembledPack, got landed) error {
	upload := store.RemotePack{Destination: h.dest.Name, UploadedRunID: runID, KeyFingerprints: got.keys}
	if cs := got.fingerprint; cs != nil {
		upload.ChecksumAlgo = sql.NullString{String: cs.Algo, Valid: true}
		upload.Checksum = sql.NullString{String: cs.Value, Valid: true}
		upload.VerifiedAtNs = sql.NullInt64{Int64: store.NowNs(), Valid: true}
	}
	if err := h.store.RecordPack(ctx, pack.toWrite(runID), upload); err != nil {
		return fmt.Errorf("record pack %s: %w", hex.EncodeToString(pack.key), err)
	}
	return nil
}

// buildOnePack assembles content from srcs starting at index start into a
// single staged pack, closing it when the compressed output reaches the
// dest.PackSize band (or srcs is exhausted). It returns the staged pack and
// the index of the next unpacked source. The caller uploads the pack and
// removes its temp file (uploadPack does).
func (h *packedHandler) buildOnePack(srcs []store.PathDelta, start int, level zstd.EncoderLevel) (assembledPack, int, error) {
	tmp, err := os.CreateTemp("", "squirrel-pack-*")
	if err != nil {
		return assembledPack{}, 0, fmt.Errorf("stage pack: %w", err)
	}
	discard := func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }
	pw, err := newPackWriter(tmp, level)
	if err != nil {
		discard()
		return assembledPack{}, 0, err
	}
	i := start
	for i < len(srcs) {
		d := srcs[i]
		src := packSource{
			contentID: d.ContentID,
			blake3:    d.Blake3,
			size:      d.SizeBytes,
			srcPath:   filepath.Join(h.vol.Path, filepath.FromSlash(d.Path)),
		}
		if err := pw.add(src); err != nil {
			pw.close() // release the encoder before dropping the staged pack
			discard()
			return assembledPack{}, 0, fmt.Errorf("pack %s: %w", d.Path, err)
		}
		i++
		if pw.compressedSize() >= h.dest.PackSize {
			break
		}
	}
	key, size, members, err := pw.finish()
	if err != nil {
		discard()
		return assembledPack{}, 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return assembledPack{}, 0, fmt.Errorf("close staged pack: %w", err)
	}
	return assembledPack{tmpPath: tmp.Name(), key: key, compressedSize: size, members: members}, i, nil
}

// uploadPack lands one staged pack at packs/<pack-key hex>, confirmed at
// its compressed size and its key — the BLAKE3 of those bytes — then
// removes the temp file.
func (h *packedHandler) uploadPack(ctx context.Context, runID int64, pack assembledPack) (landed, error) {
	defer func() { _ = os.Remove(pack.tmpPath) }()
	names, err := h.art.naming(ctx)
	if err != nil {
		return landed{}, fmt.Errorf("upload pack %s: %w", hex.EncodeToString(pack.key), err)
	}
	got, err := putArtifact(ctx, h.art, runID, artifactPut{name: packName(names, pack.key), src: pack.tmpPath, size: pack.compressedSize, sum: pack.key})
	if err != nil {
		return landed{}, fmt.Errorf("upload pack %s: %w", hex.EncodeToString(pack.key), err)
	}
	return got, nil
}

// uploadPlacementMap writes the run's placement map and confirms it landed
// at the expected size. Every run uploads one — an empty run yields an
// empty map — so each success leaves the landing evidence the watermark
// check looks for.
func (h *packedHandler) uploadPlacementMap(ctx context.Context, placements []PlacementEntry, runID int64) error {
	body, err := encodePlacementMap(placements)
	if err != nil {
		return err
	}
	return putBytes(ctx, h.art, runID, mapName(runID), body, "placement map")
}

// packName is one pack under the destination-root packs/ directory. The
// basename is namer.pack's.
func packName(names namer, packKey []byte) string {
	return path.Join(PacksDirName, names.pack(packKey))
}

// mapName is one run's placement map under the destination-root packs/
// directory.
func mapName(runID int64) string {
	return path.Join(PacksDirName, packMapPrefix+strconv.FormatInt(runID, 10))
}

// zstdEncoderLevel maps the config's 1..4 zstd level onto klauspost's
// fastest..best encoder levels (validated to this range at config load).
func zstdEncoderLevel(level int) zstd.EncoderLevel {
	switch level {
	case 1:
		return zstd.SpeedFastest
	case 2:
		return zstd.SpeedDefault
	case 4:
		return zstd.SpeedBestCompression
	default:
		return zstd.SpeedBetterCompression
	}
}

// packSource is one content to add to a pack: its identity, indexed size,
// and the local file the bytes are read from.
type packSource struct {
	contentID int64
	blake3    []byte
	size      int64
	srcPath   string
}

// packedMember is a content's placement inside a pack under assembly: the
// data offset and length in the uncompressed tar, and the content's id.
type packedMember struct {
	contentID int64
	offset    int64
	length    int64
}

// assembledPack is one staged, uploaded-pending pack: the temp file holding
// its compressed bytes, the pack key (BLAKE3 of those bytes), the
// compressed size, and its members.
type assembledPack struct {
	tmpPath        string
	key            []byte
	compressedSize int64
	members        []packedMember
}

func (p assembledPack) toWrite(runID int64) store.PackWrite {
	members := make([]store.PackMember, len(p.members))
	for i, m := range p.members {
		members[i] = store.PackMember{
			ContentID:  m.contentID,
			ByteOffset: m.offset,
			ByteLength: m.length,
		}
	}
	return store.PackWrite{
		Pack: store.Pack{
			PackKey:      p.key,
			SizeBytes:    p.compressedSize,
			CreatedRunID: runID,
		},
		Members: members,
	}
}

// countWriter counts the bytes written through it, so pack assembly can
// track both the uncompressed tar offset of each member and the compressed
// output size for the PackSize band.
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// packWriter assembles one deterministic pack: a normalized PAX tar of
// members named by BLAKE3 hex, solid-compressed with a single zstd stream
// whose bytes are hashed to yield the pack key. ucount tracks the
// uncompressed tar position (for member offsets); ccount tracks the
// compressed output (for the size band and the final size); the hasher runs
// over the compressed bytes.
type packWriter struct {
	hasher  *blake3.Hasher
	ccount  *countWriter
	zw      *zstd.Encoder
	ucount  *countWriter
	tw      *tar.Writer
	members []packedMember
}

// newPackWriter wires tar → uncompressed counter → zstd → compressed
// counter → (dst, hasher). Concurrency is pinned to one so the compressed
// bytes — and thus the pack key — are reproducible for a given input and
// level: a retry that rebuilds a pack whose record is missing finds its
// bytes already at their name.
func newPackWriter(dst io.Writer, level zstd.EncoderLevel) (*packWriter, error) {
	hasher := blake3.New()
	ccount := &countWriter{w: io.MultiWriter(dst, hasher)}
	zw, err := zstd.NewWriter(ccount, zstd.WithEncoderLevel(level), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, fmt.Errorf("new zstd writer: %w", err)
	}
	ucount := &countWriter{w: zw}
	return &packWriter{
		hasher: hasher,
		ccount: ccount,
		zw:     zw,
		ucount: ucount,
		tw:     tar.NewWriter(ucount),
	}, nil
}

// add streams one content into the pack under a normalized header (zeroed
// mtime/uid/gid, fixed read-only mode, PAX format) and records its data
// span in the uncompressed tar. The bytes are re-hashed as they are read
// and a drift from the indexed hash fails the build (errContentDrift), so a
// size+mtime-preserving in-place edit never lands in a pack under the wrong
// hash — the invariant every stored object holds, applied to packed content.
func (p *packWriter) add(src packSource) error {
	f, err := os.Open(src.srcPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", src.srcPath, err)
	}
	defer f.Close()
	hdr := &tar.Header{
		Name:     hex.EncodeToString(src.blake3),
		Mode:     0o444,
		Size:     src.size,
		ModTime:  time.Unix(0, 0),
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}
	if err := p.tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write tar header: %w", err)
	}
	offset := p.ucount.n
	digest := blake3.New()
	n, err := io.Copy(p.tw, io.TeeReader(f, digest))
	if err != nil {
		return fmt.Errorf("write %s into pack: %w", src.srcPath, err)
	}
	if n != src.size {
		return fmt.Errorf("%s changed size to %d, indexed as %d", src.srcPath, n, src.size)
	}
	if !bytes.Equal(digest.Sum(nil), src.blake3) {
		return fmt.Errorf("%w: %s no longer matches %s", errContentDrift, src.srcPath, hex.EncodeToString(src.blake3))
	}
	p.members = append(p.members, packedMember{
		contentID: src.contentID,
		offset:    offset,
		length:    src.size,
	})
	return nil
}

// compressedSize reports the compressed bytes emitted so far. zstd buffers
// internally, so this lags the true output until finish flushes — good
// enough for a target band, and it never over-reports.
func (p *packWriter) compressedSize() int64 { return p.ccount.n }

// finish flushes the tar and zstd streams and returns the pack key (BLAKE3
// of the compressed bytes), the compressed size, and the members.
func (p *packWriter) finish() ([]byte, int64, []packedMember, error) {
	if err := p.tw.Close(); err != nil {
		_ = p.zw.Close() // release the encoder even when the tar close fails
		return nil, 0, nil, fmt.Errorf("close tar: %w", err)
	}
	if err := p.zw.Close(); err != nil {
		return nil, 0, nil, fmt.Errorf("close zstd: %w", err)
	}
	return p.hasher.Sum(nil), p.ccount.n, p.members, nil
}

// close releases the tar writer and zstd encoder on the abandon path — a
// pack dropped before finish() (e.g. an add failure). klauspost's zstd
// encoder holds a background goroutine and buffers, so an unclosed writer
// leaks across a long run. Best-effort; only call when finish() did not run.
func (p *packWriter) close() {
	_ = p.tw.Close()
	_ = p.zw.Close()
}

// packedHandler satisfies the sealed handler interface.
var _ Handler = (*packedHandler)(nil)
