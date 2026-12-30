package sync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// mirrorRereadShare is the share of the stored bytes one verify pass re-reads
// among the verified copies no server hash speaks for, least recently verified
// first: a tenth, so every byte is read again within about ten passes.
const mirrorRereadShare = 10

// verifyMirror checks every copy a native mirror holds by squirrel's
// records, the live and the displaced ones: each gets one Lstat against its
// recorded size and mtime. An sftp server's hash command then confirms the
// copies with a recorded SHA-256, and of the others a slice is re-read through
// BLAKE3. A copy that is gone or changed is marked lost, which
// latches the destination's alarm, demotes its volume's evidence to
// presence+size, and makes the next push write the path again if the index
// still holds that content there. A copy that can't be read loses its
// verification and demotes the evidence alike, without an alarm, until a
// pass reads it. A lost copy that is back at its place counts again, and one
// that no finished pass has reported is this pass's finding.
func verifyMirror(ctx context.Context, s *store.Store, dest *config.Destination, rep *RemoteVerifyReport) error {
	rows, err := s.ListStoredRemotePaths(ctx, dest.Name)
	if err != nil {
		return fmt.Errorf("list recorded mirror copies for %q: %w", dest.Name, err)
	}
	lost, err := s.ListLostRemotePaths(ctx, dest.Name)
	if err != nil {
		return fmt.Errorf("list lost mirror copies for %q: %w", dest.Name, err)
	}
	rep.Paths = len(rows)
	pass := &mirrorPass{s: s, dest: dest, rep: rep, lostIn: map[int64]bool{}}
	if len(rows) == 0 {
		return pass.lookForLostAlone(ctx, lost)
	}
	if err := pass.begin(ctx); err != nil {
		return err
	}
	return pass.record(ctx, pass.run(ctx, rows, lost))
}

// lookForLostAlone is the pass over a mirror that stores no copy. Its look for
// the lost ones is on record as a run, so that it can be ended from outside. The
// pass counts as a check when a copy is back, a loss is still to be reported or
// the look fails.
func (p *mirrorPass) lookForLostAlone(ctx context.Context, lost []store.StoredRemotePath) error {
	var lookErr error
	if len(lost) > 0 {
		if err := p.begin(ctx); err != nil {
			return err
		}
		lookErr = p.run(ctx, nil, lost)
	}
	unshown, err := p.s.ListUnshownLostPaths(ctx, p.dest.Name, 0)
	lookErr = cmp.Or(lookErr, err)
	if lookErr == nil && p.rep.PathsBack == 0 && len(unshown) == 0 {
		return p.foundNothing(ctx, len(lost))
	}
	if p.rep.RunID == 0 {
		if err := p.begin(ctx); err != nil {
			return err
		}
	}
	return p.record(ctx, lookErr)
}

// foundNothing ends a pass that proves nothing about the destination. Its run,
// where it has one, gets no verify-destination note, so it counts as no check
// and an earlier failure stands. The standing alarm is judged.
func (p *mirrorPass) foundNothing(ctx context.Context, lost int) error {
	p.rep.PathsLost = lost
	if p.rep.RunID != 0 {
		if err := p.s.FinishRunChanged(ctx, p.rep.RunID, store.RunStatusSuccess, "", 0, 0); err != nil {
			return fmt.Errorf("finish verify run %d: %w", p.rep.RunID, err)
		}
	}
	_, err := judgeStandingAlarm(ctx, p.s, p.rep)
	return err
}

func (p *mirrorPass) begin(ctx context.Context) error {
	runID, err := p.s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		return fmt.Errorf("record verify run: %w", err)
	}
	p.rep.RunID = runID
	return nil
}

func (p *mirrorPass) record(ctx context.Context, verifyErr error) error {
	if verifyErr == nil {
		verifyErr = cmp.Or(p.reportUnshownLosses(ctx), p.s.EndTombstones(ctx, p.dest.Name, p.rep.RunID), p.unread.err())
	}
	if err := demoteVolumes(ctx, p.s, p.dest.Name, p.lostIn); err != nil && verifyErr == nil {
		verifyErr = err
	}
	if err := recordVerifyOutcome(ctx, p.s, p.rep, verifyErr); err != nil {
		return err
	}
	if verifyErr == nil && p.rep.Clean() && p.rep.Unchecked == 0 {
		return upgradeFingerprintVectors(ctx, p.s, p.dest.Name)
	}
	return verifyErr
}

// mirrorPass is one verify pass over a native mirror: where it reports, the
// volumes holding a copy whose proof it withdrew, and the copies it could not
// read.
type mirrorPass struct {
	s      *store.Store
	dest   *config.Destination
	rep    *RemoteVerifyReport
	lostIn map[int64]bool
	// volumes are the ones whose marker the root held when the pass began.
	volumes []string
	unread  unreadFiles
}

// mirrorCopy is one recorded copy as a verify pass addresses it.
type mirrorCopy struct {
	store.StoredRemotePath
	name string // where the copy is, relative to the destination root
}

// run checks the marker of every volume with stored copies before any of
// them, so a disk that is not mounted, or a share emptied from under its
// root, fails the pass instead of reading as every copy gone. A mirror with
// lost copies alone needs the marker of one of their volumes.
func (p *mirrorPass) run(ctx context.Context, rows, lost []store.StoredRemotePath) error {
	tr, _, err := openReadOnly(ctx, p.dest)
	if err != nil {
		return err
	}
	defer func() { _ = tr.Close() }()
	p.volumes = storedVolumes(rows)
	if len(rows) == 0 {
		p.volumes, err = p.volumesLeft(ctx, tr, storedVolumes(lost))
	} else {
		err = requireVolumeMarkers(ctx, tr, p.dest, namer{}, p.volumes)
	}
	if err != nil {
		return fmt.Errorf("%w; nothing was checked", err)
	}
	// A pass that was interrupted leaves proof whose tombstones it didn't end.
	if err := p.s.EndTombstones(ctx, p.dest.Name, p.rep.RunID); err != nil {
		return err
	}
	var intact []mirrorCopy
	for _, r := range rows {
		c := mirrorCopy{StoredRemotePath: r, name: storedCopyName(r)}
		ok, err := p.statCopy(ctx, tr, c)
		if err != nil {
			return err
		}
		if ok {
			intact = append(intact, c)
		}
	}
	if err := p.checkContent(ctx, tr, intact); err != nil {
		return err
	}
	return p.takeBackCopies(ctx, tr, lost)
}

func storedVolumes(rows []store.StoredRemotePath) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range rows {
		if !seen[r.Volume] {
			seen[r.Volume] = true
			out = append(out, r.Volume)
		}
	}
	return out
}

// damagedMarkerAdvice is the way out of a volume marker that is damaged.
const damagedMarkerAdvice = "if the file is damaged, move it away, keeping it, and push with --init"

// requireVolumeMarkers fails unless each volume's directory on the root
// holds the .squirrel-volume marker naming it.
func requireVolumeMarkers(ctx context.Context, tr transport, dest *config.Destination, names namer, volumes []string) error {
	for _, v := range volumes {
		name := path.Join(names.volumeDir(v), volmark.MarkerName)
		data, err := readSmallFile(ctx, tr, name, maxMarkerBytes)
		var damaged undecryptableError
		switch {
		case errors.As(err, &damaged):
			return fmt.Errorf("destination %q: read %s: %w — %s", dest.Name, name, err, damagedMarkerAdvice)
		case err != nil:
			return fmt.Errorf("destination %q: read %s: %w — the disk may not be mounted, or the root is wrong", dest.Name, name, err)
		}
		m, err := volmark.Parse(data)
		if err == nil && m.Volume != v {
			err = fmt.Errorf("it names volume %q", m.Volume)
		}
		if err != nil {
			return fmt.Errorf("destination %q: %s: %w — %s", dest.Name, name, err, damagedMarkerAdvice)
		}
	}
	return nil
}

// storedCopyName is where a live copy sits, <volume>/<path>, or a displaced
// one, <volume>/.squirrel-history/run-<displaced run>/<path>. For a lost row
// it is where the copy was.
func storedCopyName(r store.StoredRemotePath) string {
	if r.DisplacedRunID.Valid {
		return historyName(r.Volume, r.DisplacedRunID.Int64, r.Path)
	}
	return path.Join(r.Volume, r.Path)
}

// statCopy checks one copy's size and mtime and reports whether it is
// intact. A copy that is gone or changed is recorded as a finding, one that
// can't be looked at as unread.
func (p *mirrorPass) statCopy(ctx context.Context, tr transport, c mirrorCopy) (bool, error) {
	e, err := tr.Stat(ctx, c.name)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, errParentNotDir):
		return false, p.loseMissing(ctx, tr, c)
	case err != nil:
		return false, p.failToRead(ctx, tr, c, fmt.Errorf("stat %s: %w", c.name, err))
	case !matchesRecord(e, c.RemotePath):
		return false, p.loseCopy(ctx, c, &p.rep.PathsChanged)
	}
	return true, nil
}

// checkContent checks what the intact copies hold. On sftp the server's hash
// command confirms what it can; of the others, rereadSlice says which are read.
func (p *mirrorPass) checkContent(ctx context.Context, tr transport, copies []mirrorCopy) error {
	if !readsBack(p.dest) {
		var err error
		if copies, err = p.checkOnServer(ctx, tr, copies); err != nil {
			return err
		}
	}
	return p.rereadCopies(ctx, tr, rereadSlice(copies))
}

// rereadSlice picks the copies one pass re-reads: every one without a
// verification, and of the verified ones the least recently verified, until
// they cover mirrorRereadShare of the bytes the destination holds, and
// always at least one. copies come in ListStoredRemotePaths' order.
func rereadSlice(copies []mirrorCopy) []mirrorCopy {
	var total int64
	for _, c := range copies {
		total += c.SizeBytes
	}
	var read int64
	var verified int
	for i, c := range copies {
		if !c.Verified {
			continue
		}
		if verified > 0 && read*mirrorRereadShare >= total {
			return copies[:i]
		}
		verified++
		read += c.SizeBytes
	}
	return copies
}

// rereadCopies hashes each copy as the destination returns it and compares it
// with its content: a match stamps the fingerprint its row records, or earns
// it, and other bytes are a finding. A copy whose row changed since the pass
// read it counts as unchecked and is left to the next pass.
func (p *mirrorPass) rereadCopies(ctx context.Context, tr transport, copies []mirrorCopy) error {
	for _, c := range copies {
		read, err := readCopy(ctx, tr, c.name)
		if errors.Is(err, fs.ErrNotExist) {
			if err := p.loseMissing(ctx, tr, c); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			if err := p.failToRead(ctx, tr, c, fmt.Errorf("re-read %s: %w", c.name, err)); err != nil {
				return err
			}
			continue
		}
		algo, sum, matches := read.fingerprint(p.dest, c.RemotePath)
		if !matches {
			if err := p.loseCopy(ctx, c, &p.rep.PathsChanged); err != nil {
				return err
			}
			continue
		}
		if err := p.stamp(ctx, c, algo, sum, &p.rep.PathsReread); err != nil {
			return err
		}
	}
	return nil
}

// stamp records that c's bytes just hashed to sum, and counts it in confirmed.
func (p *mirrorPass) stamp(ctx context.Context, c mirrorCopy, algo, sum string, confirmed *int) error {
	stamped, err := p.s.RecordRemotePathVerified(ctx, c.ID, algo, sum, store.NowNs(), c.Verified, p.rep.RunID)
	if err != nil {
		return err
	}
	countStamp(p.rep, stamped, confirmed)
	return nil
}

// takeBackCopies takes back each lost copy that is at its place again. Any other
// stays lost with nothing to report, unless the pass is cancelled or the root or
// the connection is gone, which ends it. A volume a sync is working on is left
// to the next pass.
func (p *mirrorPass) takeBackCopies(ctx context.Context, tr transport, lost []store.StoredRemotePath) error {
	look, err := p.volumesWithMarker(ctx, tr, storedVolumes(lost))
	if err != nil {
		return err
	}
	filled := map[string]bool{}
	for _, r := range lost {
		c := mirrorCopy{StoredRemotePath: r, name: storedCopyName(r)}
		if !look[c.Volume] || filled[c.name] {
			continue
		}
		algo, sum, err := p.lookForCopy(ctx, tr, c)
		if sum != "" {
			filled[c.name], err = p.takeBack(ctx, tr, c, algo, sum)
		}
		switch {
		case errors.Is(err, store.ErrSyncLocked):
			look[c.Volume] = false
		case err != nil:
			return err
		}
	}
	return ctx.Err()
}

// volumesLeft is which of volumes, on a mirror that stores no copy, the root
// holds the marker of: a volume may have left, folder and all. None at all reads
// as a disk that is not mounted or the wrong one, and fails.
func (p *mirrorPass) volumesLeft(ctx context.Context, tr transport, volumes []string) ([]string, error) {
	var left []string
	var lacking error
	for _, v := range volumes {
		err := requireVolumeMarkers(ctx, tr, p.dest, namer{}, []string{v})
		switch {
		case err == nil:
			left = append(left, v)
		case lacking == nil:
			lacking = err
		}
	}
	if len(left) == 0 {
		return nil, lacking
	}
	return left, nil
}

// volumesWithMarker reports which of volumes the root holds the marker of. A
// volume may have left the mirror, folder and all, so one without its marker
// fails the pass only when the markers the pass began with are gone too.
func (p *mirrorPass) volumesWithMarker(ctx context.Context, tr transport, volumes []string) (map[string]bool, error) {
	marked := map[string]bool{}
	for _, v := range volumes {
		if requireVolumeMarkers(ctx, tr, p.dest, namer{}, []string{v}) == nil {
			marked[v] = true
		} else if err := requireVolumeMarkers(ctx, tr, p.dest, namer{}, p.volumes); err != nil {
			return nil, err
		}
	}
	return marked, nil
}

// lookForCopy reads the lost copy at its place when its size and mtime are as
// recorded, and returns the fingerprint the read earns when it is the recorded
// content, and none otherwise.
func (p *mirrorPass) lookForCopy(ctx context.Context, tr transport, c mirrorCopy) (algo, sum string, err error) {
	there, err := p.statLost(ctx, tr, c)
	if !there {
		return "", "", err
	}
	read, err := readCopy(ctx, tr, c.name)
	if err != nil {
		return "", "", p.lookFailed(ctx, tr, c, err)
	}
	algo, sum, matches := read.fingerprint(p.dest, c.RemotePath)
	if !matches {
		return "", "", nil
	}
	return algo, sum, nil
}

func (p *mirrorPass) statLost(ctx context.Context, tr transport, c mirrorCopy) (bool, error) {
	e, err := tr.Stat(ctx, c.name)
	if err != nil {
		return false, p.lookFailed(ctx, tr, c, err)
	}
	return matchesRecord(e, c.RemotePath), nil
}

// lookFailed is nil where a failed look at a lost copy just leaves it lost, and
// the error that ends the pass where it is cancelled or the root or the volume's
// marker is gone.
func (p *mirrorPass) lookFailed(ctx context.Context, tr transport, c mirrorCopy, lookErr error) error {
	absent := errors.Is(lookErr, fs.ErrNotExist) || errors.Is(lookErr, errParentNotDir)
	if absent || ctx.Err() == nil && requireVolumeMarkers(ctx, tr, p.dest, namer{}, []string{c.Volume}) == nil {
		return nil
	}
	return fmt.Errorf("look for the lost copy %s: %w", c.name, lookErr)
}

// takeBack takes c back under its volume's lock and reports whether it did. It
// looks once more there: a sync may have moved the copy since the pass read it.
func (p *mirrorPass) takeBack(ctx context.Context, tr transport, c mirrorCopy, algo, sum string) (bool, error) {
	lock, err := p.s.LockSync(c.Volume, p.dest.Name)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	if there, err := p.statLost(ctx, tr, c); !there {
		return false, err
	}
	taken, err := p.s.TakeBackRemotePath(ctx, c.ID, algo, sum, p.rep.RunID)
	if err != nil || !taken {
		return false, err
	}
	p.rep.Paths++
	p.rep.PathsBack++
	p.rep.PathsReread++
	return true, nil
}

// loseMissing is loseCopy for a copy the destination does not show, once its
// volume's marker says the root is still there: without it the pass ends.
func (p *mirrorPass) loseMissing(ctx context.Context, tr transport, c mirrorCopy) error {
	if err := requireVolumeMarkers(ctx, tr, p.dest, namer{}, []string{c.Volume}); err != nil {
		return fmt.Errorf("%s is absent: %w", c.name, err)
	}
	return p.loseCopy(ctx, c, &p.rep.PathsMissing)
}

// loseCopy demotes the volume's evidence and then marks a copy lost, which
// raises the destination's alarm, and lists its name under the finding, unless
// a push moved its row since the pass read it. The demotion comes first:
// later passes report nothing for a lost row, so an interruption after the
// mark would leave the evidence standing for a peer to pull. Through lostIn the
// pass demotes once more at its end, after a push that judged the volume before
// the mark.
func (p *mirrorPass) loseCopy(ctx context.Context, c mirrorCopy, finding *[]string) error {
	if err := p.s.DemoteFingerprintVerifiedVector(ctx, c.VolumeID, p.dest.Name); err != nil {
		return err
	}
	moved, raised, err := p.s.LoseStoredRemotePath(ctx, c.ID, c.State, store.DestinationAlarm{
		Destination: p.dest.Name, Kind: store.AlarmKindVerifyMismatch,
		Detail: lostAlarmDetail, RaisedRunID: p.rep.RunID,
	})
	if err != nil || !moved {
		return err
	}
	*finding = append(*finding, c.name)
	p.rep.AlarmRaised = p.rep.AlarmRaised || raised
	p.lostIn[c.VolumeID] = true
	return nil
}

// maxLostCopiesNamed bounds how many lost copies a kept alarm lists.
const maxLostCopiesNamed = 10

// lostCopiesReason names what the destination has not got back, a path's
// current version before an old one, the ways it comes back, and where the other
// ways out are.
func lostCopiesReason(destination string, lost []store.StoredRemotePath) string {
	label := func(r store.StoredRemotePath) string {
		if r.Superseded {
			return "an earlier version of " + strconv.Quote(storedCopyName(r))
		}
		return strconv.Quote(storedCopyName(r))
	}
	slices.SortFunc(lost, func(a, b store.StoredRemotePath) int {
		return cmp.Or(cmp.Compare(a.DisplacedRunID.Int64, b.DisplacedRunID.Int64), cmp.Compare(label(a), label(b)))
	})
	var names []string
	for _, r := range lost {
		names = append(names, label(r))
	}
	names = slices.Compact(names)
	if more := len(names) - maxLostCopiesNamed; more > 0 {
		names = append(names[:maxLostCopiesNamed], fmt.Sprintf("and %d more", more))
	}
	return fmt.Sprintf("it still lacks %s: `squirrel sync %s --to %s` writes a file that is on this machine again, and a copy that is back in its place with its old size and time counts again after `squirrel verify %s`; see \"A mirror copy is gone or changed\" in the verification guide",
		strings.Join(names, ", "), lost[0].Volume, destination, destination)
}

// failToRead notes that the copy could not be read and withdraws its
// verification, unless readErr ends the pass (see unreadFiles.note).
func (p *mirrorPass) failToRead(ctx context.Context, tr transport, c mirrorCopy, readErr error) error {
	if err := p.unread.note(ctx, tr, p.dest, namer{}, p.volumes, readErr); err != nil {
		return err
	}
	p.lostIn[c.VolumeID] = true
	return p.s.WithdrawRemotePathVerification(ctx, c.ID)
}

// demoteVolumes demotes the evidence of every volume a pass withdrew a proof
// in, so the offload gate stops taking the destination's word for that
// volume as a whole.
func demoteVolumes(ctx context.Context, s *store.Store, destination string, lostIn map[int64]bool) error {
	for volumeID := range lostIn {
		if err := s.DemoteFingerprintVerifiedVector(ctx, volumeID, destination); err != nil {
			return err
		}
	}
	return nil
}
