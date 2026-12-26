package sync

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

// RemoteVerifyReport summarises one verification pass over a
// destination's recorded objects and packs, or a native
// mirror's recorded copies. Every recorded object lands in exactly one of
// Verified, Pending, Missing, Mismatched, or Unchecked.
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
	// PathsReread counts the copies a re-read through BLAKE3 confirmed:
	// on a local disk, the least recently verified share of them.
	PathsReread int
	// PathsMissing and PathsChanged name, relative to the destination root,
	// the copies found gone and the ones found with another size, mtime or
	// BLAKE3. Their records are marked lost.
	PathsMissing []string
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
		len(r.PathsMissing) == 0 && len(r.PathsChanged) == 0
}

// failures counts the recorded artifacts this pass found missing, changed or
// lacking a key.
func (r RemoteVerifyReport) failures() int {
	return r.LackingKey + len(r.Missing) + len(r.Mismatched) + len(r.PacksMissing) + len(r.PackMismatched) +
		len(r.PathsMissing) + len(r.PathsChanged)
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

// artifactChecksums is what a pass read of a destination's artifacts: the
// checksums of each stored one, keyed by basename then hash name (none for
// one nobody recorded), its size, and the recorded ones present but not hashed
// this pass, which count neither as verified nor as a finding. failed are the
// ones among those that could not be read, and unread counts them.
type artifactChecksums struct {
	byName    map[string]map[string]string
	sizes     map[string]int64
	unchecked map[string]bool
	failed    map[string]bool
	unread    unreadFiles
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
// Either sweep can be empty. A pass with unread artifacts fails once both
// sweeps are through.
func (p *packedPass) run(ctx context.Context, src transportChecksums, rows []store.RemoteObjectRecord, packs []store.RemotePackRecord) error {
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
	return p.unread.err()
}

// loseObject records that a recorded object is gone or different, which
// withdraws the proof it gave and, unless an operator acknowledged the loss,
// latches the alarm.
func (p *packedPass) loseObject(ctx context.Context, row store.RemoteObjectRecord) (store.Loss, error) {
	p.noteStoredAs(row.Blake3, objectName(p.names, row.Blake3))
	loss, err := p.s.LoseRemoteObject(ctx, row.ContentID, p.alarm, p.rep != nil)
	if err != nil {
		return store.Loss{}, err
	}
	p.raised = p.raised || loss.Raised
	return loss, p.noteLost(p.s.ListVolumesHoldingContent(ctx, row.ContentID))
}

// losePack is loseObject for a pack and every content it holds.
func (p *packedPass) losePack(ctx context.Context, row store.RemotePackRecord) (store.Loss, error) {
	p.noteStoredAs(row.PackKey, packName(p.names, row.PackKey))
	loss, err := p.s.LoseRemotePack(ctx, row.PackID, p.alarm, p.rep != nil)
	if err != nil {
		return store.Loss{}, err
	}
	p.raised = p.raised || loss.Raised
	return loss, p.noteLost(p.s.ListVolumesHoldingPack(ctx, row.PackID))
}

// withdrawObject withdraws the proof of an object the pass could not read.
func (p *packedPass) withdrawObject(ctx context.Context, row store.RemoteObjectRecord) error {
	if err := p.s.WithdrawRemoteObjectVerification(ctx, row.ContentID, p.dest.Name); err != nil {
		return err
	}
	return p.noteLost(p.s.ListVolumesHoldingContent(ctx, row.ContentID))
}

// withdrawPack is withdrawObject for a pack.
func (p *packedPass) withdrawPack(ctx context.Context, row store.RemotePackRecord) error {
	if err := p.s.WithdrawRemotePackVerification(ctx, row.PackID, p.dest.Name); err != nil {
		return err
	}
	return p.noteLost(p.s.ListVolumesHoldingPack(ctx, row.PackID))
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

func (p *packedPass) noteLost(volumeIDs []int64, err error) error {
	if err != nil {
		return fmt.Errorf("list volumes holding a lost artifact on %q: %w", p.dest.Name, err)
	}
	for _, id := range volumeIDs {
		p.lostIn[id] = true
	}
	return nil
}

// artifact is one recorded object or pack as a verify pass judges it: the
// record, where the report counts it, and what the pass can do to the record.
type artifact struct {
	key            []byte
	dir, name      string // of its file under the root
	algo, checksum sql.NullString
	storedSize     int64
	lossOnRecord   bool // when the pass listed it

	missing           *[]string
	mismatched        *[]RemoteObjectMismatch
	acknowledged      *[]string
	pending, verified *int

	lose     func(context.Context) (store.Loss, error)
	withdraw func(context.Context) error
	stamp    func(context.Context) (bool, error)
	forget   func(context.Context) error
}

func (p *packedPass) objectArtifact(row store.RemoteObjectRecord) artifact {
	return artifact{
		key: row.Blake3, dir: ObjectsDirName, name: p.names.object(row.Blake3), algo: row.ChecksumAlgo, checksum: row.Checksum,
		storedSize: storedSize(p.dest, false, row.SizeBytes), lossOnRecord: row.LostRunID.Valid,
		missing: &p.rep.Missing, mismatched: &p.rep.Mismatched, acknowledged: &p.rep.Acknowledged,
		pending: &p.rep.Pending, verified: &p.rep.Verified,
		lose:     func(ctx context.Context) (store.Loss, error) { return p.loseObject(ctx, row) },
		withdraw: func(ctx context.Context) error { return p.withdrawObject(ctx, row) },
		stamp: func(ctx context.Context) (bool, error) {
			return p.s.MarkRemoteObjectVerified(ctx, row.RemoteObject, store.NowNs())
		},
		forget: func(ctx context.Context) error { return p.s.ForgetRemoteObjectLoss(ctx, row.RemoteObject) },
	}
}

func (p *packedPass) packArtifact(row store.RemotePackRecord) artifact {
	return artifact{
		key: row.PackKey, dir: PacksDirName, name: p.names.pack(row.PackKey), algo: row.ChecksumAlgo, checksum: row.Checksum,
		storedSize: storedSize(p.dest, true, row.SizeBytes), lossOnRecord: row.LostRunID.Valid,
		missing: &p.rep.PacksMissing, mismatched: &p.rep.PackMismatched, acknowledged: &p.rep.PacksAcknowledged,
		pending: &p.rep.PacksPending, verified: &p.rep.PacksVerified,
		lose:     func(ctx context.Context) (store.Loss, error) { return p.losePack(ctx, row) },
		withdraw: func(ctx context.Context) error { return p.withdrawPack(ctx, row) },
		stamp: func(ctx context.Context) (bool, error) {
			return p.s.MarkRemotePackVerified(ctx, row.RemotePack, store.NowNs())
		},
		forget: func(ctx context.Context) error { return p.s.ForgetRemotePackLoss(ctx, row.RemotePack) },
	}
}

// judge applies what the destination holds of an artifact to its record and
// the report. One with a loss on record is back once this pass confirms it, and
// is lost, or known as acknowledged, until then.
func (p *packedPass) judge(ctx context.Context, src transportChecksums, got artifactChecksums, a artifact) error {
	hashes, found := got.byName[a.name]
	switch {
	case !found:
		return p.finding(ctx, a, func() { *a.missing = append(*a.missing, hex.EncodeToString(a.key)) })
	case got.failed[a.name]:
		return p.judgeUnread(ctx, a)
	case got.unchecked[a.name] && a.lossOnRecord:
		return p.judgeUnhashed(ctx, got.sizes[a.name], a)
	case got.unchecked[a.name]:
		countUnchecked(p.rep, a.algo.Valid, a.pending)
		return nil
	}
	if m, bad := contentMismatch(p.dest, hashes, a.key); bad {
		return p.mismatch(ctx, a, m)
	}
	switch {
	case !a.algo.Valid && a.lossOnRecord:
		return p.judgeUnhashed(ctx, got.sizes[a.name], a)
	case !a.algo.Valid:
		*a.pending++
		return nil
	case hashes[a.algo.String] != a.checksum.String:
		return p.mismatch(ctx, a, a.differs(hashes[a.algo.String]))
	}
	return p.stamp(ctx, src, got.sizes[a.name], a)
}

// stamp records that this pass confirmed a. A copy with a loss on record is
// looked at once more first: a push may have found it gone since the pass read
// it, and leaves such a record as it is.
func (p *packedPass) stamp(ctx context.Context, src transportChecksums, size int64, a artifact) error {
	if a.lossOnRecord {
		there, err := src.stillThere(ctx, path.Join(a.dir, a.name), size)
		if err != nil {
			return err
		}
		if !there {
			return p.mismatch(ctx, a, RemoteObjectMismatch{Hash: hex.EncodeToString(a.key)})
		}
	}
	stamped, err := a.stamp(ctx)
	if err != nil {
		return err
	}
	countStamp(p.rep, stamped, a.verified)
	return nil
}

// finding records the loss of a, which report lists unless an operator
// acknowledged it before.
func (p *packedPass) finding(ctx context.Context, a artifact, report func()) error {
	loss, err := a.lose(ctx)
	switch {
	case err != nil:
		return err
	case loss.Acknowledged:
		p.acknowledged(a)
	default:
		report()
	}
	return nil
}

func (p *packedPass) acknowledged(a artifact) {
	*a.acknowledged = append(*a.acknowledged, hex.EncodeToString(a.key))
}

func (p *packedPass) mismatch(ctx context.Context, a artifact, m RemoteObjectMismatch) error {
	return p.finding(ctx, a, func() { *a.mismatched = append(*a.mismatched, m) })
}

// differs is the finding that the destination reports actual for a's recorded
// fingerprint, empty when it can't tell.
func (a artifact) differs(actual string) RemoteObjectMismatch {
	return RemoteObjectMismatch{Hash: hex.EncodeToString(a.key), Algo: a.algo.String, Recorded: a.checksum.String, Actual: actual}
}

// unconfirmed takes a loss on record whose file this pass can neither confirm
// nor find wrong. One no pass has reported is this pass's finding, so that an
// acknowledgement can cover it, and one reported before leaves a unchecked.
func (p *packedPass) unconfirmed(ctx context.Context, a artifact) (store.Loss, error) {
	loss, err := a.lose(ctx)
	switch {
	case err != nil:
	case loss.Acknowledged:
		p.acknowledged(a)
	case loss.Reported:
		p.rep.Unchecked++
	default:
		*a.mismatched = append(*a.mismatched, RemoteObjectMismatch{Hash: hex.EncodeToString(a.key)})
	}
	return loss, err
}

// judgeUnread judges a file the pass could not read. An acknowledged loss
// leaves the pass as it was, and every other record loses its proof.
func (p *packedPass) judgeUnread(ctx context.Context, a artifact) error {
	if !a.lossOnRecord {
		countUnchecked(p.rep, a.algo.Valid, a.pending)
		return a.withdraw(ctx)
	}
	loss, err := p.unconfirmed(ctx, a)
	if loss.Acknowledged {
		p.unread.count--
	}
	return err
}

// judgeUnhashed judges a file at the place of a loss on record that no checksum
// can confirm. A record without a fingerprint never vouched for more than the
// file's size, so a file of that size is back. One with a fingerprint stays
// lost.
func (p *packedPass) judgeUnhashed(ctx context.Context, size int64, a artifact) error {
	switch {
	case a.algo.Valid:
		_, err := p.unconfirmed(ctx, a)
		return err
	case size != a.storedSize:
		return p.mismatch(ctx, a, RemoteObjectMismatch{Hash: hex.EncodeToString(a.key), Algo: "size",
			Recorded: strconv.FormatInt(a.storedSize, 10), Actual: strconv.FormatInt(size, 10)})
	}
	*a.pending++
	return a.forget(ctx)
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

// verifyObjects compares the remote listing against the recorded rows and
// applies the per-object outcome to the store and the report.
func (p *packedPass) verifyObjects(ctx context.Context, src transportChecksums, rows []store.RemoteObjectRecord) error {
	got, err := src.objects(ctx, rows)
	if err != nil {
		return fmt.Errorf("read object checksums from %q: %w", p.dest.Name, err)
	}
	p.unread.add(got.unread)
	matched := 0
	for _, row := range rows {
		a := p.objectArtifact(row)
		if _, ok := got.byName[a.name]; ok {
			matched++
		}
		if err := p.judge(ctx, src, got, a); err != nil {
			return err
		}
	}
	p.rep.Unrecorded = len(got.byName) - matched
	return nil
}

// verifyPacks compares the remote packs/ listing against the recorded pack
// rows and applies the per-pack outcome. One fingerprint check per pack
// vouches for every content it holds, so a packed destination is swept per
// pack rather than per member.
func (p *packedPass) verifyPacks(ctx context.Context, src transportChecksums, packs []store.RemotePackRecord) error {
	got, err := src.packs(ctx, packs)
	if err != nil {
		return fmt.Errorf("read pack checksums from %q: %w", p.dest.Name, err)
	}
	p.unread.add(got.unread)
	for _, row := range packs {
		if err := p.judge(ctx, src, got, p.packArtifact(row)); err != nil {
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
		errMsg = fmt.Sprintf("%d object(s)/pack(s)/mirror copies failed verification on %q", rep.failures(), rep.Destination)
	}
	note := fmt.Sprintf("destination=%s objects=%d verified=%d pending=%d mismatched=%d missing=%d unrecorded=%d packs=%d packs_verified=%d packs_pending=%d packs_mismatched=%d packs_missing=%d unchecked=%d lacking_key=%d paths=%d paths_reread=%d paths_changed=%d paths_missing=%d paths_back=%d acknowledged=%d",
		rep.Destination, rep.Objects, rep.Verified, rep.Pending, len(rep.Mismatched), len(rep.Missing), rep.Unrecorded,
		rep.Packs, rep.PacksVerified, rep.PacksPending, len(rep.PackMismatched), len(rep.PacksMissing),
		rep.Unchecked, rep.LackingKey, rep.Paths, rep.PathsReread, len(rep.PathsChanged), len(rep.PathsMissing), rep.PathsBack,
		len(rep.Acknowledged)+len(rep.PacksAcknowledged))
	if err := s.AppendRunAudit(ctx, store.RunAuditEntry{
		RunID: rep.RunID, Transition: store.TransitionVerifyDestination, Note: note,
	}); err != nil {
		return err
	}
	// A verification pass records nothing new at the destination, so a
	// clean one folds away as steady-state noise (#182); a finding stays
	// visible through the run's status.
	finishErr := s.FinishRunChanged(ctx, rep.RunID, status, errMsg, int64(rep.Objects+rep.Packs+rep.Paths), 0)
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
