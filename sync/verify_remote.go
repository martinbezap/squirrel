package sync

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

// RemoteVerifyReport summarises one verification pass over a
// destination's recorded objects and packs, or a native
// mirror's recorded copies. Every recorded object lands in exactly one of
// Verified, Pending, Missing, Mismatched, Unchecked, or Acknowledged.
type RemoteVerifyReport struct {
	Destination string
	RunID       int64
	// Objects is the number of recorded upload rows examined.
	Objects int
	// Verified objects matched their recorded fingerprint and had
	// verified_at_ns stamped.
	Verified int
	// Pending objects have no fingerprint: their landing confirmed none,
	// and only a landing records one.
	Pending int
	// Unrecorded counts objects present under the destination's objects/
	// directory with no upload record — orphans of runs that failed
	// before recording, harmless without a manifest mapping them.
	Unrecorded int
	// Missing lists recorded objects (hex hash keys) absent from the
	// remote listing.
	Missing    []string
	Mismatched []RemoteObjectMismatch
	// StoredAs maps the hash of a missing or mismatched object or pack to
	// its file's name under the destination root, where the two differ.
	StoredAs map[string]string
	// Unchecked counts recorded objects, packs and mirror copies that are
	// present but that this pass could not vouch for: an sftp server without
	// the hash command or one recorded under another hash_algo, which keeps
	// its proof, a read that failed, which withdraws it, or a record that
	// changed while the pass ran: a proof withdrawn by then stays withdrawn.
	// None is a finding.
	Unchecked int
	// LackingKey counts the recorded objects and packs that name a key the key
	// file lacks, whatever else the pass finds of them; LackedKeys names
	// those keys.
	LackingKey int
	LackedKeys []string

	// Pack counters mirror the object ones for a packed destination's
	// per-pack sweep — one fingerprint check per pack vouches for every
	// content it holds. Zero on a mirror.
	Packs int
	// PacksVerified matched their recorded fingerprint and had
	// verified_at_ns refreshed.
	PacksVerified int
	// PacksPending have no fingerprint.
	PacksPending int
	// PacksMissing lists recorded packs (hex key) absent from the remote
	// listing.
	PacksMissing []string
	// PackMismatched lists packs whose server checksum no longer matches
	// the recorded one (Hash holds the pack key hex).
	PackMismatched []RemoteObjectMismatch

	// Acknowledged and PacksAcknowledged name the objects and packs whose
	// loss an operator acknowledged and whose copy this pass did not find
	// back. Neither is a finding.
	Acknowledged      []string
	PacksAcknowledged []string

	// Paths counts a native mirror's recorded copies, the live and the
	// displaced ones; each is checked by size and mtime. Zero on a
	// packed destination.
	Paths int
	// PathsBack counts the copies recorded as lost that the pass found back at
	// their place. Paths counts them too.
	PathsBack int
	// PathsLost counts, on a mirror that stores no copy, the lost ones a pass
	// found none of.
	PathsLost int
	// PathsHashed counts the copies an sftp server's hash command confirmed.
	PathsHashed int
	// PathsReread counts the copies a re-read through BLAKE3 confirmed: every
	// unverified one, and of the others the least recently verified share.
	PathsReread int
	// PathsMissing and PathsChanged name, relative to the destination root,
	// the copies found gone and the ones found with another size, mtime or
	// BLAKE3. Their records are marked lost. PathsMissing also names the lost
	// copies that are still gone and no finished pass had reported.
	PathsMissing []string
	// PathsEarlier counts, by name, the entries of PathsMissing that are earlier
	// versions of what was written at their path since.
	PathsEarlier map[string]int
	PathsChanged []string

	// AlarmRaised is true when this pass latched a new standing alarm on
	// the destination because it was not clean (#157, F30). A pass on an
	// already-alarmed destination leaves it false (the latch was already
	// there). AlarmCleared is true when a clean pass auto-cleared a
	// previously standing alarm, and AlarmKept says why a clean pass left
	// one standing, empty otherwise. All three drive the CLI's surfacing;
	// the authoritative state lives in the destination_alarms latch.
	AlarmRaised  bool
	AlarmCleared bool
	AlarmKept    string

	MachineCheck
}

// RemoteObjectMismatch is one object whose provider checksum no longer
// matches the fingerprint recorded at upload time — potential corruption
// or tampering at the destination. The recorded fingerprint stays for
// inspection and for the next comparison. Algo is empty for an object or pack
// recorded as lost that a pass could not confirm is back.
type RemoteObjectMismatch struct {
	Hash     string
	Algo     string
	Recorded string
	// Actual is the provider's current value, or empty when the remote
	// no longer exposes the recorded algo for the object.
	Actual string
}

// Clean reports whether every recorded object, pack and mirror copy was
// accounted for without a mismatch, acknowledged losses aside, and the key file
// holds the keys they need.
func (r RemoteVerifyReport) Clean() bool {
	return r.LackingKey == 0 && len(r.Missing) == 0 && len(r.Mismatched) == 0 &&
		len(r.PacksMissing) == 0 && len(r.PackMismatched) == 0 &&
		len(r.PathsMissing) == 0 && len(r.PathsChanged) == 0 && len(r.Lost) == 0
}

// failures counts the recorded artifacts this pass found missing, changed or
// lacking a key.
func (r RemoteVerifyReport) failures() int {
	return r.LackingKey + len(r.Missing) + len(r.Mismatched) + len(r.PacksMissing) + len(r.PackMismatched) +
		len(r.PathsMissing) + len(r.PathsChanged) + len(r.Lost)
}

// VerifyRemote hashes every object and pack recorded on a packed
// destination again, through squirrel's own transport — a local disk's read
// back through BLAKE3, an sftp server's hashed by its hash command — and
// compares each with the fingerprint recorded at upload time. A mirror's
// copies are checked by verifyMirror. Matches stamp verified_at_ns; artifacts
// with a pending fingerprint stay pending, since what the destination reports
// now is compared with nothing squirrel sent; mismatches and missing files
// land loudly on the report. A recorded object or pack found missing or
// mismatched loses its verified_at_ns, and the evidence of every volume
// holding a file of it is demoted, so the offload gate stops taking the
// destination's word for that content. The pass reads the destination and
// updates local verification state only.
//
// The pass is recorded as a kind='audit' run: success when every object
// checked out, partial when objects mismatched or went missing, failed
// when the pass itself aborted. A 'verify-destination' runs_audit entry
// carries the destination name and counters.
//
// One pass per destination runs at a time, and a second one is refused with
// store.ErrVerifyRunning before it reads or records anything: a pass stamps
// proof from what it read earlier, which would undo what a later read found.
func VerifyRemote(ctx context.Context, s *store.Store, dest *config.Destination) (RemoteVerifyReport, error) {
	rep := RemoteVerifyReport{Destination: dest.Name}
	if !dest.Verifiable() {
		return rep, fmt.Errorf("destination %q is a kopia repository, which squirrel keeps no records of to re-check: kopia verifies it on every sync", dest.Name)
	}
	lock, err := s.LockVerify(dest.Name)
	if err != nil {
		return rep, err
	}
	defer func() { _ = lock.Close() }()
	if dest.Layout == config.LayoutMirror {
		return rep, verifyMirror(ctx, s, dest, &rep)
	}
	rows, err := s.ListRemoteObjects(ctx, dest.Name)
	if err != nil {
		return rep, fmt.Errorf("list recorded objects for %q: %w", dest.Name, err)
	}
	rep.Objects = len(rows)
	packs, err := s.ListRemotePacks(ctx, dest.Name)
	if err != nil {
		return rep, fmt.Errorf("list recorded packs for %q: %w", dest.Name, err)
	}
	rep.Packs = len(packs)
	if len(rows) == 0 && len(packs) == 0 {
		_, err := judgeStandingAlarm(ctx, s, &rep)
		return rep, err
	}
	runID, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		return rep, fmt.Errorf("record verify run: %w", err)
	}
	rep.RunID = runID

	countLackedKeys(dest, rows, packs, &rep)
	verifyErr := verifyThrough(ctx, s, dest, rows, packs, &rep)
	if err := recordVerifyOutcome(ctx, s, &rep, verifyErr); err != nil {
		return rep, err
	}
	// A clean pass that checked everything re-stamps the vector of each volume
	// whose present content is all fingerprinted, which renews the age of its
	// evidence. Like RunPair's advance, a failure here surfaces as the
	// command's error even though the audit run closed.
	if verifyErr == nil && rep.Clean() && rep.Unchecked == 0 {
		if err := upgradeFingerprintVectors(ctx, s, dest.Name); err != nil {
			return rep, err
		}
	}
	return rep, verifyErr
}

// countLackedKeys reports the recorded objects and packs whose keys the key
// file lacks. It reads the records alone, so the finding stands also when the
// root does not open. A key file that can't be read or parsed is left to the
// opening of the root to report.
func countLackedKeys(dest *config.Destination, rows []store.RemoteObjectRecord, packs []store.RemotePackRecord, rep *RemoteVerifyReport) {
	if !dest.Encrypted {
		return
	}
	var held []string
	k, err := keys.Read(dest.KeyFile)
	switch {
	case err == nil:
		held = k.Fingerprints()
	case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, keys.ErrNoKey):
		return
	}
	needed := make([][]string, 0, len(rows)+len(packs))
	for _, r := range rows {
		needed = append(needed, r.KeyFingerprints)
	}
	for _, p := range packs {
		needed = append(needed, p.KeyFingerprints)
	}
	for _, record := range needed {
		if lacked := keys.Lacking(record, held); len(lacked) > 0 {
			rep.LackingKey++
			rep.LackedKeys = append(rep.LackedKeys, lacked...)
		}
	}
	slices.Sort(rep.LackedKeys)
	rep.LackedKeys = slices.Compact(rep.LackedKeys)
}

// upgradeFingerprintVectors re-stamps the durability vector of every
// volume as fingerprint-verified where the destination now carries a
// verified fingerprint behind all its present content
// (UpgradeDestinationVectorToFingerprintVerified is a no-op for a volume
// that was never pushed to the destination or still has a pending
// artifact, so iterating every volume is safe and self-limiting).
func upgradeFingerprintVectors(ctx context.Context, s *store.Store, destination string) error {
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return fmt.Errorf("verify %q: self node: %w", destination, err)
	}
	volumes, err := s.ListVolumes(ctx)
	if err != nil {
		return fmt.Errorf("verify %q: list volumes: %w", destination, err)
	}
	for _, v := range volumes {
		if _, err := s.UpgradeDestinationVectorToFingerprintVerified(ctx, v.ID, destination, self.ID); err != nil {
			return fmt.Errorf("verify %q: upgrade vector for volume %q: %w", destination, v.Name, err)
		}
	}
	return nil
}

// verifyThrough runs the sweeps against dest through squirrel's own
// transport, once its volume markers show the root is the right one, and
// demotes the evidence of the volumes a sweep found an artifact lost in.
func verifyThrough(ctx context.Context, s *store.Store, dest *config.Destination, rows []store.RemoteObjectRecord, packs []store.RemotePackRecord, rep *RemoteVerifyReport) error {
	volumes, err := markedVolumes(ctx, s, dest.Name, rows, packs)
	if err != nil {
		return err
	}
	tr, names, err := openReadOnly(ctx, dest, volumes...)
	if err != nil {
		return err
	}
	defer func() { _ = tr.Close() }()
	if err := requireVolumeMarkers(ctx, tr, dest, names, volumes); err != nil {
		return fmt.Errorf("%w; nothing was checked", err)
	}
	pass := &packedPass{s: s, dest: dest, names: names, rep: rep, alarm: lossAlarm(dest.Name, rep.RunID), lostIn: map[int64]bool{}}
	verifyErr := pass.run(ctx, transportChecksums{tr: tr, dest: dest, names: names, volumes: volumes}, rows, packs)
	rep.AlarmRaised = rep.AlarmRaised || pass.raised
	if err := demoteVolumes(ctx, s, dest.Name, pass.lostIn); err != nil && verifyErr == nil {
		verifyErr = err
	}
	return verifyErr
}

// markedVolumes names the volumes whose marker the destination's root must
// hold before a sweep may call an artifact missing: those with a successful
// sync to it, and those whose runs uploaded a recorded artifact, which a
// failed sync leaves behind too.
func markedVolumes(ctx context.Context, s *store.Store, destination string, rows []store.RemoteObjectRecord, packs []store.RemotePackRecord) ([]string, error) {
	volumes, err := syncedVolumes(ctx, s, destination)
	if err != nil {
		return nil, err
	}
	runs := map[int64]bool{}
	for _, r := range rows {
		runs[r.UploadedRunID] = true
	}
	for _, p := range packs {
		runs[p.UploadedRunID] = true
	}
	all, err := s.ListVolumes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	names := make(map[int64]string, len(all))
	for _, v := range all {
		names[v.ID] = v.Name
	}
	for id := range runs {
		run, err := s.GetRun(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("lookup upload run %d: %w", id, err)
		}
		if name, ok := names[run.VolumeID.Int64]; ok && !slices.Contains(volumes, name) {
			volumes = append(volumes, name)
		}
	}
	return volumes, nil
}

// syncedVolumes names the volumes that have a successful sync to the
// destination: those whose marker its root must hold.
func syncedVolumes(ctx context.Context, s *store.Store, destination string) ([]string, error) {
	all, err := s.ListVolumes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	var out []string
	for _, v := range all {
		_, err := s.LatestSuccessfulSyncRun(ctx, v.ID, destination, store.PushToDestination)
		switch {
		case err == nil:
			out = append(out, v.Name)
		case !store.IsNotFound(err):
			return nil, fmt.Errorf("lookup last successful sync of %q to %q: %w", v.Name, destination, err)
		}
	}
	return out, nil
}

// packedPass is one judgement of a packed destination's records, by a verify
// pass or by a push that found some of them lacking: where it reports, nothing
// for a push, the alarm a loss latches and whether this pass latched it, the
// volumes holding a file of an artifact whose proof it withdrew, and the
// artifacts it could not read.
type packedPass struct {
	s      *store.Store
	dest   *config.Destination
	names  namer
	rep    *RemoteVerifyReport
	alarm  store.DestinationAlarm
	raised bool
	lostIn map[int64]bool
	unread unreadFiles
}

// lossAlarm is the alarm a lost object or pack latches, found by run runID.
func lossAlarm(destination string, runID int64) store.DestinationAlarm {
	return store.DestinationAlarm{
		Destination: destination, Kind: store.AlarmKindVerifyMismatch,
		Detail: "recorded objects or packs missing or changed", RaisedRunID: runID,
	}
}

// run sweeps the destination's recorded content objects and its recorded
// packs — one fingerprint check per pack vouching for all its members.
// Either sweep can be empty. Once both are through, the pass ends the
// tombstones of what is proven, and unread artifacts fail it.
func (p *packedPass) run(ctx context.Context, src transportChecksums, rows []store.RemoteObjectRecord, packs []store.RemotePackRecord) error {
	// A pass that was interrupted leaves proof whose tombstones it didn't end.
	if err := p.s.EndTombstones(ctx, p.dest.Name, p.alarm.RaisedRunID); err != nil {
		return err
	}
	if len(rows) > 0 {
		if err := p.verifyObjects(ctx, src, rows); err != nil {
			return err
		}
	}
	if len(packs) > 0 {
		if err := p.verifyPacks(ctx, src, packs); err != nil {
			return err
		}
	}
	return cmp.Or(p.s.EndTombstones(ctx, p.dest.Name, p.alarm.RaisedRunID), p.unread.err())
}

// lose records that the object or pack id is gone or different, which
// withdraws the proof it gave and, unless an operator acknowledged the loss,
// latches the alarm.
func (p *packedPass) lose(ctx context.Context, kind store.UploadKind, id int64) (store.Loss, error) {
	if err := p.demoteHolders(ctx, kind, id); err != nil {
		return store.Loss{}, err
	}
	loss, err := p.s.LoseUpload(ctx, kind, id, p.alarm, p.rep != nil)
	if err != nil {
		return store.Loss{}, err
	}
	p.raised = p.raised || loss.Raised
	return loss, nil
}

// withdraw withdraws the proof of an object or pack the pass could not read.
func (p *packedPass) withdraw(ctx context.Context, record store.ListedUpload) error {
	withdraw := p.s.WithdrawRemoteObjectVerification
	if record.Kind == store.PackUpload {
		withdraw = p.s.WithdrawRemotePackVerification
	}
	if err := p.demoteHolders(ctx, record.Kind, record.ID); err != nil {
		return err
	}
	return withdraw(ctx, record.ID, record.Destination)
}

// demoteHolders demotes the evidence of the volumes holding a file of an artifact
// that is about to lose its proof, and notes them in lostIn. It comes first, so
// that a pass killed in between leaves no evidence for a peer to pull.
func (p *packedPass) demoteHolders(ctx context.Context, kind store.UploadKind, id int64) error {
	holding := p.s.ListVolumesHoldingContent
	if kind == store.PackUpload {
		holding = p.s.ListVolumesHoldingPack
	}
	volumeIDs, err := holding(ctx, id)
	if err != nil {
		return fmt.Errorf("list volumes holding a lost artifact on %q: %w", p.dest.Name, err)
	}
	for _, id := range volumeIDs {
		if p.lostIn[id] {
			continue
		}
		if err := p.s.DemoteFingerprintVerifiedVector(ctx, id, p.dest.Name); err != nil {
			return err
		}
		p.lostIn[id] = true
	}
	return nil
}

func (p *packedPass) noteStoredAs(hash []byte, name string) {
	key := hex.EncodeToString(hash)
	if p.rep == nil || path.Base(name) == key {
		return
	}
	if p.rep.StoredAs == nil {
		p.rep.StoredAs = map[string]string{}
	}
	p.rep.StoredAs[key] = name
}

// artifact is one recorded object or pack as a verify pass judges it: the
// record as the pass listed it, and where the report counts it.
type artifact struct {
	record         store.ListedUpload
	key            []byte
	dir, name      string // of its file under the root
	algo, checksum sql.NullString

	missing           *[]string
	mismatched        *[]RemoteObjectMismatch
	acknowledged      *[]string
	pending, verified *int
}

func (p *packedPass) objectArtifact(row store.RemoteObjectRecord) artifact {
	return artifact{
		record: store.ListedUpload{Kind: store.ObjectUpload, ID: row.ContentID, Destination: row.Destination, VerifiedAtNs: row.VerifiedAtNs, LostRunID: row.LostRunID},
		key:    row.Blake3, dir: ObjectsDirName, name: p.names.object(row.Blake3), algo: row.ChecksumAlgo, checksum: row.Checksum,
		missing: &p.rep.Missing, mismatched: &p.rep.Mismatched, acknowledged: &p.rep.Acknowledged,
		pending: &p.rep.Pending, verified: &p.rep.Verified,
	}
}

func (p *packedPass) packArtifact(row store.RemotePackRecord) artifact {
	return artifact{
		record: store.ListedUpload{Kind: store.PackUpload, ID: row.PackID, Destination: row.Destination, VerifiedAtNs: row.VerifiedAtNs, LostRunID: row.LostRunID},
		key:    row.PackKey, dir: PacksDirName, name: p.names.pack(row.PackKey), algo: row.ChecksumAlgo, checksum: row.Checksum,
		missing: &p.rep.PacksMissing, mismatched: &p.rep.PackMismatched, acknowledged: &p.rep.PacksAcknowledged,
		pending: &p.rep.PacksPending, verified: &p.rep.PacksVerified,
	}
}

// read hashes the file of a and judges it right away. A file that can't be read
// is judged as unread, unless that ends the pass (see unreadFiles.note).
func (p *packedPass) read(ctx context.Context, src transportChecksums, a artifact) error {
	hashes, readErr := src.hash(ctx, path.Join(a.dir, a.name), a.algo.String)
	if readErr != nil {
		if err := p.unread.note(ctx, src.tr, p.dest, p.names, src.volumes, fmt.Errorf("hash %s: %w", a.name, readErr)); err != nil {
			return fmt.Errorf("read checksums in %s/ on %q: %w", a.dir, p.dest.Name, err)
		}
	}
	return p.judge(ctx, src, a, hashes, readErr != nil)
}

// judge applies what an artifact's file gave to its record and the report:
// hashes are its checksums, nil where it was not hashed, and unread says that
// reading it failed. A loss on record ends once this pass confirms the copy by
// its checksum, and is a finding, or known as acknowledged, until then.
func (p *packedPass) judge(ctx context.Context, src transportChecksums, a artifact, hashes map[string]string, unread bool) error {
	switch {
	case hashes == nil && a.record.LostRunID.Valid:
		return p.unconfirmed(ctx, a)
	case unread:
		countUnchecked(p.rep, a.algo.Valid, a.pending)
		return p.withdraw(ctx, a.record)
	case hashes == nil:
		countUnchecked(p.rep, a.algo.Valid, a.pending)
		return nil
	}
	if m, bad := contentMismatch(p.dest, hashes, a.key); bad {
		return p.mismatch(ctx, a, m)
	}
	switch {
	case !a.algo.Valid && a.record.LostRunID.Valid:
		return p.unconfirmed(ctx, a)
	case !a.algo.Valid:
		*a.pending++
		return nil
	case hashes[a.algo.String] != a.checksum.String:
		return p.mismatch(ctx, a, a.differs(hashes[a.algo.String]))
	}
	return p.stamp(ctx, src, a)
}

// stamp records that this pass confirmed a. A copy with a loss on record is
// looked at once more first: a push may have found it gone since the pass read
// it, and leaves such a record as it is.
func (p *packedPass) stamp(ctx context.Context, src transportChecksums, a artifact) error {
	if a.record.LostRunID.Valid {
		there, err := src.stillThere(ctx, path.Join(a.dir, a.name))
		if err != nil {
			return err
		}
		if !there {
			return p.unconfirmed(ctx, a)
		}
	}
	stamped, err := p.s.MarkUploadVerified(ctx, a.record, store.NowNs(), p.rep.RunID)
	if err != nil {
		return err
	}
	countStamp(p.rep, stamped, a.verified)
	return nil
}

// finding records the loss of a, which report lists unless an operator
// acknowledged it before.
func (p *packedPass) finding(ctx context.Context, a artifact, report func()) error {
	p.noteStoredAs(a.key, path.Join(a.dir, a.name))
	loss, err := p.lose(ctx, a.record.Kind, a.record.ID)
	switch {
	case err != nil:
		return err
	case loss.Acknowledged:
		*a.acknowledged = append(*a.acknowledged, hex.EncodeToString(a.key))
	default:
		report()
	}
	return nil
}

func (p *packedPass) mismatch(ctx context.Context, a artifact, m RemoteObjectMismatch) error {
	return p.finding(ctx, a, func() { *a.mismatched = append(*a.mismatched, m) })
}

// unconfirmed is the finding that this pass can't confirm a copy with a loss on
// record.
func (p *packedPass) unconfirmed(ctx context.Context, a artifact) error {
	return p.mismatch(ctx, a, RemoteObjectMismatch{Hash: hex.EncodeToString(a.key)})
}

// differs is the finding that the destination reports actual for a's recorded
// fingerprint, empty when it can't tell.
func (a artifact) differs(actual string) RemoteObjectMismatch {
	return RemoteObjectMismatch{Hash: hex.EncodeToString(a.key), Algo: a.algo.String, Recorded: a.checksum.String, Actual: actual}
}

// countUnchecked counts an artifact the destination could not hash this
// pass: as unchecked when its row records a fingerprint, as still pending
// when it records none.
func countUnchecked(rep *RemoteVerifyReport, fingerprinted bool, pending *int) {
	if fingerprinted {
		rep.Unchecked++
		return
	}
	*pending++
}

// countStamp counts a matching artifact or copy as verified, or as unchecked
// when its record changed while the pass ran and took no stamp.
func countStamp(rep *RemoteVerifyReport, stamped bool, verified *int) {
	if stamped {
		*verified++
		return
	}
	rep.Unchecked++
}

// contentMismatch is the finding when a destination reports the BLAKE3 of an
// artifact whose name says what its BLAKE3 must be (an object's content hash,
// a pack's key) and the two differ. An encrypted destination stores other
// bytes than the name speaks of, and its recorded fingerprint is the check.
func contentMismatch(dest *config.Destination, hashes map[string]string, want []byte) (RemoteObjectMismatch, bool) {
	got := hashes[store.ChecksumAlgoBlake3]
	if dest.Encrypted || got == "" || got == hex.EncodeToString(want) {
		return RemoteObjectMismatch{}, false
	}
	return RemoteObjectMismatch{Hash: hex.EncodeToString(want), Algo: store.ChecksumAlgoBlake3, Recorded: hex.EncodeToString(want), Actual: got}, true
}

// verifyObjects judges the recorded objects and counts the files among them that
// no record names.
func (p *packedPass) verifyObjects(ctx context.Context, src transportChecksums, rows []store.RemoteObjectRecord) error {
	artifacts := make([]artifact, len(rows))
	for i, row := range rows {
		artifacts[i] = p.objectArtifact(row)
	}
	unrecorded, err := p.sweep(ctx, src, ObjectsDirName, artifacts)
	p.rep.Unrecorded = unrecorded
	return err
}

// verifyPacks judges the recorded packs. One fingerprint check per pack vouches
// for every content it holds, so a packed destination is swept per pack.
func (p *packedPass) verifyPacks(ctx context.Context, src transportChecksums, packs []store.RemotePackRecord) error {
	artifacts := make([]artifact, len(packs))
	for i, row := range packs {
		artifacts[i] = p.packArtifact(row)
	}
	_, err := p.sweep(ctx, src, PacksDirName, artifacts)
	return err
}

// sweep judges the artifacts recorded in dir: at once those the listing lacks,
// and each other one as soon as its file is read. unrecorded counts the files in
// dir that none of them names.
func (p *packedPass) sweep(ctx context.Context, src transportChecksums, dir string, artifacts []artifact) (unrecorded int, err error) {
	there, err := src.list(ctx, dir)
	if err != nil {
		return 0, err
	}
	var present, absent []artifact
	for _, a := range artifacts {
		if there[a.name] {
			present = append(present, a)
		} else {
			absent = append(absent, a)
		}
	}
	if err := p.loseAbsent(ctx, src, absent); err != nil {
		return 0, err
	}
	for _, a := range present {
		if err := p.read(ctx, src, a); err != nil {
			return 0, err
		}
	}
	return len(there) - len(present), nil
}

// loseAbsent records the artifacts whose file the listing lacks as missing, once
// the volume markers show again that the root is the right one.
func (p *packedPass) loseAbsent(ctx context.Context, src transportChecksums, absent []artifact) error {
	if len(absent) == 0 {
		return nil
	}
	if err := requireVolumeMarkers(ctx, src.tr, p.dest, p.names, src.volumes); err != nil {
		return fmt.Errorf("%w; nothing more was checked", err)
	}
	for _, a := range absent {
		if err := p.finding(ctx, a, func() { *a.missing = append(*a.missing, hex.EncodeToString(a.key)) }); err != nil {
			return err
		}
	}
	return nil
}

// recordVerifyOutcome finishes the pass's audit run and appends the
// 'verify-destination' runs_audit entry naming the destination and
// counters.
func recordVerifyOutcome(ctx context.Context, s *store.Store, rep *RemoteVerifyReport, verifyErr error) error {
	status := store.RunStatusSuccess
	errMsg := ""
	switch {
	case verifyErr != nil:
		status = store.RunStatusFailed
		errMsg = verifyErr.Error()
	case !rep.Clean():
		status = store.RunStatusPartial
		errMsg = cmp.Or(rep.lostSummary(), fmt.Sprintf("%d object(s)/pack(s)/mirror copies failed verification on %q", rep.failures(), rep.Destination))
	}
	note := fmt.Sprintf("destination=%s objects=%d verified=%d pending=%d mismatched=%d missing=%d unrecorded=%d packs=%d packs_verified=%d packs_pending=%d packs_mismatched=%d packs_missing=%d unchecked=%d lacking_key=%d paths=%d paths_hashed=%d paths_reread=%d paths_changed=%d paths_missing=%d paths_back=%d still_lost=%d offloaded=%d offloaded_missing=%d",
		rep.Destination, rep.Objects, rep.Verified, rep.Pending, len(rep.Mismatched), len(rep.Missing), rep.Unrecorded,
		rep.Packs, rep.PacksVerified, rep.PacksPending, len(rep.PackMismatched), len(rep.PacksMissing),
		rep.Unchecked, rep.LackingKey, rep.Paths, rep.PathsHashed, rep.PathsReread, len(rep.PathsChanged), len(rep.PathsMissing), rep.PathsBack,
		len(rep.Acknowledged)+len(rep.PacksAcknowledged)+len(rep.LostAcknowledged), rep.Freed, len(rep.Lost))
	if err := s.AppendRunAudit(ctx, store.RunAuditEntry{
		RunID: rep.RunID, Transition: store.TransitionVerifyDestination, Note: note,
	}); err != nil {
		return err
	}
	// A verification pass records nothing new at the destination, so a
	// clean one folds away as steady-state noise (#182); a finding stays
	// visible through the run's status.
	finishErr := s.FinishRunChanged(ctx, rep.RunID, status, errMsg, int64(rep.Objects+rep.Packs+rep.Paths+rep.Freed), 0)
	if finishErr != nil {
		finishErr = fmt.Errorf("finish verify run %d: %w", rep.RunID, finishErr)
		if rep.Clean() {
			return finishErr
		}
	}
	return errors.Join(finishErr, applyVerifyAlarm(ctx, s, rep, verifyErr))
}

// applyVerifyAlarm latches or clears the destination's standing alarm from
// this pass's outcome (#157, F30). A pass that detected a mismatch, a lacking
// key or a missing object/pack/copy raises the alarm (idempotent — a re-detection
// keeps the original "in alarm since"), even when it aborted afterwards: a
// mirror's findings are already recorded by then. A clean pass auto-clears
// a standing alarm (see autoClearAlarm). A pass
// that aborted with no finding proves nothing about the destination's
// integrity, so it neither raises nor clears — its failed run row is the
// record.
func applyVerifyAlarm(ctx context.Context, s *store.Store, rep *RemoteVerifyReport, verifyErr error) error {
	if verifyErr != nil && rep.Clean() {
		return nil
	}
	if !rep.Clean() {
		detail := fmt.Sprintf("objects mismatched=%d missing=%d, packs mismatched=%d missing=%d, mirror copies changed=%d missing=%d, lacking a key=%d",
			len(rep.Mismatched), len(rep.Missing), len(rep.PackMismatched), len(rep.PacksMissing), len(rep.PathsChanged), len(rep.PathsMissing), rep.LackingKey)
		// AlarmRaised reflects only a *newly* created latch, taken from the
		// atomic insert itself — so the CLI shouts on first detection but a
		// concurrent second raise (which found the latch already there)
		// stays quiet. No pre-read: that would be a TOCTOU race.
		raised, err := s.RaiseDestinationAlarm(ctx, rep.Destination, store.AlarmKindVerifyMismatch, detail, rep.RunID)
		if err != nil {
			return fmt.Errorf("raise standing alarm for %q: %w", rep.Destination, err)
		}
		rep.AlarmRaised = rep.AlarmRaised || raised
		return nil
	}
	return autoClearAlarm(ctx, s, rep)
}

// autoClearAlarm clears a standing alarm after a clean pass, recording the
// clear against that run, unless judgeStandingAlarm finds a reason to keep
// it. A proof withdrawn since that judgement keeps the alarm too, which is
// then judged again for the reason.
func autoClearAlarm(ctx context.Context, s *store.Store, rep *RemoteVerifyReport) error {
	standing, err := judgeStandingAlarm(ctx, s, rep)
	if err != nil || !standing || rep.AlarmKept != "" {
		return err
	}
	cleared, err := s.ClearDestinationAlarm(ctx, rep.Destination, rep.RunID)
	if err != nil {
		return fmt.Errorf("auto-clear standing alarm for %q: %w", rep.Destination, err)
	}
	rep.AlarmCleared = cleared
	if !cleared {
		_, err = judgeStandingAlarm(ctx, s, rep)
	}
	return err
}

// judgeStandingAlarm reports whether the destination is in alarm, and sets
// rep.AlarmKept when a clean pass must leave that alarm standing: the pass
// left something unchecked, a destination reset has since dropped the
// records of what was found, a recorded object or pack is without its
// verification, or the destination has not got back a copy it lost.
//
// A push withdraws the verification of what it finds gone, which may be an
// artifact this pass had already stamped.
func judgeStandingAlarm(ctx context.Context, s *store.Store, rep *RemoteVerifyReport) (bool, error) {
	alarm, err := s.GetDestinationAlarm(ctx, rep.Destination)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up standing alarm for %q: %w", rep.Destination, err)
	}
	if rep.Unchecked > 0 || alarm.Kind == store.AlarmKindVerifyMismatchBeforeReset {
		rep.AlarmKept = "this pass did not check everything it may be about"
		return true, nil
	}
	withdrawn, err := s.HasWithdrawnUploads(ctx, rep.Destination)
	if err != nil {
		return true, err
	}
	if withdrawn {
		rep.AlarmKept = fmt.Sprintf("it records an object or pack without a standing verification: run `squirrel verify %s` again, which verifies it or reports what is wrong with it", rep.Destination)
		return true, nil
	}
	lost, err := s.ListUnheldLostPaths(ctx, rep.Destination)
	if len(lost) > 0 {
		rep.AlarmKept = lostCopiesReason(rep.Destination, lost)
	}
	return true, err
}
