package sync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// filesNamedInWarning is how many files a warning about several names.
const filesNamedInWarning = 3

// errNodeTransfer marks a request the other machine didn't answer in full.
var errNodeTransfer = errors.New("transfer failed")

// peerRestore brings a volume back from another machine. It asks the machine's
// agent what it holds, fetches each wanted file by its content and places it as
// a restore from a destination does.
type peerRestore struct {
	store  *store.Store
	vol    *config.Volume
	client *nodeClient
	placer restorePlacer
	run    restoreRun
	dryRun bool
	// installRun is the run of the newest install of the index from a backup
	// which already held a push of the folder to this machine, zero without one.
	installRun int64
	// deleted are the files which the machine lists as deleted, and putBack those
	// of them which this restore brings back.
	deleted []peerFile
	putBack []peerFile
	// left names the freed files which this restore leaves out, as they were
	// deleted elsewhere.
	left []string
	// lastSent and lastReceived are the numbers of the last sync which the machine
	// got from this one, as this one and the machine counted it.
	lastSent, lastReceived int64
	// syncsTo are the machines which hear that a deleted file is back.
	syncsTo []*config.Node
}

// peerFile is one file to bring back from a machine.
type peerFile struct {
	rel     string
	digest  []byte
	size    int64
	mtimeNs int64
	// otherThere is set where the machine lists other content at rel.
	otherThere bool
}

// listedFile is one file of a machine's list.
type listedFile struct {
	peerFile
	runID int64
}

// RestoreFromNode brings a volume back from the agent of node, with the checks,
// the run and the placing of Restore. See selectFiles for which files it
// fetches.
func RestoreFromNode(ctx context.Context, s *store.Store, vol *config.Volume, node *config.Node, opts RestoreOptions) (rep Report, err error) {
	rep = Report{Volume: vol.Name, Destination: node.Name}
	pr := &peerRestore{store: s, vol: vol, client: newNodeClient(node), dryRun: opts.DryRun, syncsTo: []*config.Node{node}}
	pr.syncsTo = append(pr.syncsTo, opts.SyncNodes...)
	var listed []listedFile
	var missing int64
	var listErr error
	reach := func() bool {
		listed, missing, listErr = pr.list(ctx)
		return listErr == nil
	}
	err = restoreInto(ctx, s, vol, opts, &rep, reach, func(run restoreRun) error {
		rep.RunID, pr.run, pr.placer = run.id, run, newRestorePlacer(vol, run, opts)
		runErr := listErr
		if runErr == nil {
			runErr = pr.restore(ctx, &rep, listed, missing)
		}
		pr.placer.warnReplaced(&rep)
		finishRestore(ctx, s, run, &rep, runErr)
		return runErr
	})
	return rep, err
}

func (pr *peerRestore) restore(ctx context.Context, rep *Report, listed []listedFile, missing int64) error {
	if len(listed) == 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s lists no file of this folder: its index holds none. "+
			"If its disk has them, run `squirrel index %s` there first", rep.Destination, pr.vol.Name))
	}
	if missing > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s marks %d file(s) of this folder as missing: "+
			"they were deleted there or its disk lost them, and it can't send them. `squirrel query --missing` on %[1]s names them", rep.Destination, missing))
	}
	var err error
	if pr.installRun, err = pr.store.LatestIndexRestoreAfterPush(ctx, pr.run.volID, pr.client.node.Name); err != nil {
		return err
	}
	wanted, err := pr.selectFiles(ctx, rep, listed)
	if err != nil {
		return err
	}
	if err := pr.recordPutBack(ctx); err != nil {
		return err
	}
	return pr.fetchAll(ctx, rep, wanted)
}

// list asks the machine what it holds of the volume.
func (pr *peerRestore) list(ctx context.Context) ([]listedFile, int64, error) {
	self, err := pr.store.GetSelfNode(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("look up self node: %w", err)
	}
	resp, err := pr.client.files(ctx, syncproto.FilesRequest{Volume: pr.vol.Name, Node: self.Name})
	if err != nil {
		return nil, 0, err
	}
	listed := make([]listedFile, len(resp.Files))
	for i, e := range resp.Files {
		file, err := peerFileOf(pr.client.node.Name, e)
		if err != nil {
			return nil, 0, err
		}
		listed[i] = listedFile{peerFile: file, runID: e.AskerRunID}
	}
	pr.lastSent, pr.lastReceived = resp.LastSentRun, resp.LastReceivedRun
	pr.deleted, err = deletedFilesOf(pr.client.node.Name, resp.Deleted)
	return listed, resp.Missing, err
}

// peerFileOf checks one entry of the list that the machine named peer sent.
func peerFileOf(peer string, e syncproto.FileEntry) (peerFile, error) {
	digest, err := hex.DecodeString(e.Blake3Hex)
	if err != nil || len(digest) != 32 || e.SizeBytes < 0 {
		return peerFile{}, fmt.Errorf("%s sent no usable hash and size for %q", peer, e.Path)
	}
	return peerFile{rel: e.Path, digest: digest, size: e.SizeBytes, mtimeNs: e.MtimeNs}, nil
}

// restorablePath reports whether rel stays inside the folder and outside what
// squirrel keeps there for itself, on a disk that ignores case too.
func restorablePath(rel string) bool {
	if _, err := filepath.Localize(rel); err != nil || !validName(rel) {
		return false
	}
	folded := strings.ToLower(rel)
	return !isReservedFolderPath(folded) && folded != volmark.MarkerName && folded != volmark.TempName
}

// selectFiles picks from the machine's list. A folder new to this index takes
// all of it. Any other takes what the index has as present or offloaded, and
// the machine's version of a path where the index has lost the sync that
// brought it (see lostByIndex): after the restore of an older index those are
// the newer ones. Warnings name the rest of the list, and the paths where the
// machine holds other content than the index's version which is taken. How a Mac
// shows a folder is left out where the index doesn't have it as offloaded. Paths
// which narrow the restore also take the machine's version of a file that the
// index records as missing. To all of this come the deleted files which the paths
// ask for (see addGone).
func (pr *peerRestore) selectFiles(ctx context.Context, rep *Report, listed []listedFile) ([]peerFile, error) {
	var wanted []peerFile
	if pr.run.newHere {
		for _, f := range listed {
			if pr.run.named.Takes(f.rel) && !sqlitefiles.WalOrShm(f.rel) {
				wanted = append(wanted, f.peerFile)
			}
		}
		return pr.addDeleted(rep, wanted, listed), namedNothing(pr.run.named)
	}
	wanted, at, live, err := pr.selectIndexed(ctx, listed)
	if err != nil {
		return nil, err
	}
	var leftOut, otherContent, missing []string
	for _, f := range listed {
		i, indexed := at[f.rel]
		if !indexed && pr.leavesIgnored(f.rel) || !pr.run.named.Covers(f.rel) || indexed && bytes.Equal(f.digest, wanted[i].digest) ||
			slices.Contains(pr.left, f.rel) {
			continue
		}
		lost, err := pr.lostByIndex(ctx, f)
		if err != nil {
			return nil, err
		}
		gone := live[f.rel].Status == store.StatusMissing
		switch {
		case lost && indexed:
			wanted[i] = f.peerFile
		case indexed:
			wanted[i].otherThere = true
			otherContent = append(otherContent, f.rel)
		case lost || pr.run.named.Names(f.rel) || gone && pr.run.named.Narrowed():
			pr.run.named.Takes(f.rel)
			wanted = append(wanted, f.peerFile)
		case gone:
			missing = append(missing, f.rel)
		default:
			leftOut = append(leftOut, f.rel)
		}
	}
	if wanted, err = pr.addGone(ctx, rep, wanted, listed); err != nil {
		return nil, err
	}
	pr.warnNotTaken(rep, missing, leftOut, otherContent)
	pr.warnLeft(rep, wanted)
	return wanted, namedNothing(pr.run.named)
}

// addGone adds the deleted files which the paths ask for, those which the machine
// marks as deleted and those which this index has as gone.
func (pr *peerRestore) addGone(ctx context.Context, rep *Report, wanted []peerFile, listed []listedFile) ([]peerFile, error) {
	wanted = pr.addDeleted(rep, wanted, listed)
	gone, err := namedAndGone(ctx, pr.store, pr.run.volID, pr.run.named)
	for _, row := range gone {
		wanted = append(wanted, peerFile{rel: row.Path, digest: row.Blake3, size: row.SizeBytes, mtimeNs: row.MtimeNs})
	}
	return wanted, err
}

// warnNotTaken names what selectFiles leaves on the other machine.
func (pr *peerRestore) warnNotTaken(rep *Report, missing, leftOut, otherContent []string) {
	warnFiles(rep, missing, "this index records %[2]d file(s) as missing, such as %[3]s, and a restore without a name leaves them out: "+
		"to bring them back, name them or their folder, as in `squirrel restore "+pr.vol.Name+" <path> --from %[1]s`")
	warnFiles(rep, leftOut, "%s holds %d file(s) of this folder that this index doesn't have, such as %s: "+
		"they were deleted or renamed here, or came from another machine. They are left out. Of these, the next sync with %[1]s brings each file that this index never listed, unless its content was offloaded here; copy any other you want from its disk")
	warnFiles(rep, otherContent, "%s holds other content at %d path(s) of this folder, such as %s: "+
		"this index's version was taken, and the other one is on the disk of %[1]s")
}

// selectIndexed picks what the index has as present or offloaded, and says where in
// wanted each path is. live is the index row of each path. Of the offloaded files
// which were deleted elsewhere, it takes those which are back on the asked machine:
// listed has a file at the path, and the path is agreed as deleted with it.
func (pr *peerRestore) selectIndexed(ctx context.Context, listed []listedFile) (wanted []peerFile, at map[string]int, live map[string]store.FileRow, err error) {
	rows, err := pr.store.ListRestorableContent(ctx, pr.run.volID)
	if err != nil {
		return nil, nil, nil, err
	}
	rows = slices.DeleteFunc(rows, func(r store.PathDelta) bool {
		return !pr.run.named.Takes(r.Path) || r.Status == store.StatusPresent && pr.leavesIgnored(r.Path)
	})
	putBack, err := pr.putBackThere(ctx, listed)
	if err != nil {
		return nil, nil, nil, err
	}
	rows, pr.left, err = leaveDeletedElsewhere(ctx, pr.store, pr.run.volID, pr.run.named, rows, func(r store.PathDelta) bool {
		return putBack[r.Path]
	})
	if err != nil {
		return nil, nil, nil, err
	}
	at = make(map[string]int, len(rows))
	for _, r := range rows {
		at[r.Path] = len(wanted)
		wanted = append(wanted, peerFile{rel: r.Path, digest: r.Blake3, size: r.SizeBytes, mtimeNs: r.MtimeNs})
	}
	live, err = pr.store.LoadVolumeIndex(ctx, pr.run.volID)
	return wanted, at, live, err
}

// putBackThere is the paths of listed which are agreed as deleted with the asked
// machine.
func (pr *peerRestore) putBackThere(ctx context.Context, listed []listedFile) (map[string]bool, error) {
	node, err := pr.store.GetNodeByName(ctx, pr.client.node.Name)
	if err != nil && !store.IsNotFound(err) {
		return nil, fmt.Errorf("look up peer node: %w", err)
	}
	deleted, err := pr.store.ListAgreedDeleted(ctx, store.Peer{NodeID: node.ID, VolumeID: pr.run.volID})
	if err != nil {
		return nil, err
	}
	putBack := make(map[string]bool, len(deleted))
	for _, f := range listed {
		putBack[f.rel] = deleted[f.rel]
	}
	return putBack, nil
}

// warnLeft warns of the files in left which no deleted file of the machine's list
// brings back after all.
func (pr *peerRestore) warnLeft(rep *Report, wanted []peerFile) {
	warnDeletedElsewhere(rep, pr.vol.Name, slices.DeleteFunc(pr.left, func(rel string) bool {
		return slices.ContainsFunc(wanted, func(f peerFile) bool { return f.rel == rel })
	}))
}

// leavesIgnored reports whether rel has an ignored name, or is a -wal or -shm
// file, and nobody named it.
func (pr *peerRestore) leavesIgnored(rel string) bool {
	return (pr.vol.Ignored.Has(rel) || sqlitefiles.WalOrShm(rel)) && !pr.run.named.Names(rel)
}

// lostByIndex reports whether a sync that the index lost brought f, later than
// the index's last change at the path. An index installed from a backup lost the
// runs below the run of the install which it doesn't have. It counts its own
// runs on from the clock, so a change indexed since is later than all of them.
// A path recorded as missing holds no version to keep where it is gone from the
// volume's folder: the hub's then counts if the path's version was first seen before that
// sync and the index has never seen the hub's content.
func (pr *peerRestore) lostByIndex(ctx context.Context, f listedFile) (bool, error) {
	if f.runID == 0 || f.runID >= pr.installRun {
		return false, nil
	}
	if _, err := pr.store.GetRun(ctx, f.runID); !store.IsNotFound(err) {
		return false, err
	}
	row, err := pr.store.GetByPath(ctx, pr.run.volID, f.rel)
	_, onDisk := os.Lstat(filepath.Join(pr.vol.Path, filepath.FromSlash(f.rel)))
	if store.IsNotFound(err) {
		return true, nil
	}
	if row.Status == store.StatusMissing {
		seen, err := pr.store.GetByBlake3(ctx, f.digest)
		return len(seen) == 0 && errors.Is(onDisk, fs.ErrNotExist) && f.runID > row.FirstSeenRunID, err
	}
	return f.runID > cmp.Or(row.StatusChangedRunID.Int64, row.FirstSeenRunID), err
}

// warnFiles adds a warning about rels, if there are any. format takes the
// other side's name, their number and the first few of them.
func warnFiles(rep *Report, rels []string, format string) {
	if len(rels) > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf(format, rep.Destination, len(rels), firstNames(rels)))
	}
}

// firstNames is the first few of rels, quoted.
func firstNames(rels []string) string {
	var names []string
	for _, rel := range rels[:min(len(rels), filesNamedInWarning)] {
		names = append(names, fmt.Sprintf("%q", rel))
	}
	return strings.Join(names, ", ")
}

// fetchAll places each wanted file whose path isn't settled. A failure costs
// its own file, unless nothing after it can succeed.
func (pr *peerRestore) fetchAll(ctx context.Context, rep *Report, wanted []peerFile) error {
	inARow := 0
	databasesFirst(wanted, func(f peerFile) string { return f.rel })
	for _, f := range wanted {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !restorablePath(f.rel) {
			recordRestoreFailure(rep, f.rel, errors.New("a restore must not write this path"))
			continue
		}
		if pr.placer.settled(rep, f.rel, f.size, f.digest) {
			continue
		}
		n, err := f.size, error(nil)
		if !pr.dryRun {
			n, err = pr.client.fetchInto(ctx, pr.vol.Name, f, &pr.placer)
		}
		switch {
		case err == nil:
			rep.Transfer.Transferred++
			rep.Transfer.Bytes += n
		case endsRestore(err):
			return fmt.Errorf("fetch %s: %w", f.rel, err)
		default:
			if f.otherThere {
				err = fmt.Errorf("%s holds another version at this path now: %w", rep.Destination, err)
			}
			recordRestoreFailure(rep, f.rel, err)
		}
		if inARow++; !errors.Is(err, errNodeTransfer) {
			inARow = 0
		}
		if inARow == maxConsecutiveUploadFailures {
			return fmt.Errorf("%d transfers in a row failed, giving up: %w", inARow, err)
		}
	}
	if rep.Transfer.Errors > 0 {
		return fmt.Errorf("restore of %q from %q: %d file(s) %w", pr.vol.Name, rep.Destination, rep.Transfer.Errors, errSomeFailed)
	}
	return nil
}

// endsRestore reports whether err means no other file can arrive either: the
// other machine refuses the requests, or this disk is full.
func endsRestore(err error) bool {
	var status *peerStatusError
	if errors.As(err, &status) {
		switch status.status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return true
		}
	}
	return errors.Is(err, syscall.ENOSPC)
}

// fetchInto places one file of the volume, checked against its hash, and
// returns its size.
func (c *nodeClient) fetchInto(ctx context.Context, volume string, f peerFile, placer *restorePlacer) (int64, error) {
	body, err := c.download(ctx, "/v1/sync/fetch",
		syncproto.FetchRequest{Volume: volume, Blake3Hex: hex.EncodeToString(f.digest)})
	var refused *peerStatusError
	if errors.As(err, &refused) && refused.status == http.StatusGone {
		err = lackingError{err}
	}
	if err != nil {
		return 0, err
	}
	defer body.Close()
	n, err := placer.place(f.rel, body, f.digest, time.Unix(0, f.mtimeNs))
	if body.failed != nil {
		return 0, body.failed
	}
	return n, err
}

func (c *nodeClient) files(ctx context.Context, body syncproto.FilesRequest) (syncproto.FilesResponse, error) {
	var resp syncproto.FilesResponse
	reply, err := c.download(ctx, "/v1/sync/files", body)
	if err != nil {
		return resp, err
	}
	defer reply.Close()
	err = json.NewDecoder(reply).Decode(&resp)
	if reply.failed != nil {
		err = reply.failed
	}
	return resp, err
}

// download is the body of one reply. It is broken off once no byte arrives for
// the client's stall timeout.
type download struct {
	body     io.ReadCloser
	watchdog *stallWatchdog
	cancel   context.CancelFunc
	// failed is why the body ended early.
	failed error
}

func (d *download) Read(b []byte) (int, error) {
	n, err := d.body.Read(b)
	if n > 0 {
		d.watchdog.progress()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		d.failed = fmt.Errorf("%w: %w", errNodeTransfer, err)
	}
	return n, err
}

func (d *download) Close() {
	d.watchdog.stop()
	d.cancel()
	if d.body != nil {
		_ = d.body.Close()
	}
}

// download posts body as JSON to urlPath and returns the body of a 200. Any
// other status is a *peerStatusError.
func (c *nodeClient) download(ctx context.Context, urlPath string, body any) (*download, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", urlPath, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	d := &download{cancel: cancel, watchdog: newStallWatchdog(cancel, c.stallTimeout, c.stallTimeout)}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url(urlPath), bytes.NewReader(encoded))
	if err != nil {
		d.Close()
		return nil, fmt.Errorf("new request %s: %w", urlPath, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.node.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		d.Close()
		return nil, fmt.Errorf("%w: %s: %w", errNodeTransfer, urlPath, err)
	}
	d.body = resp.Body
	if resp.StatusCode != http.StatusOK {
		defer d.Close()
		return nil, c.refusal(urlPath, resp)
	}
	return d, nil
}

// refusal is a reply other than 200 as an error. A 404 with no JSON error
// comes from an agent which lacks the request.
func (c *nodeClient) refusal(urlPath string, resp *http.Response) error {
	var reply syncproto.ErrorResponse
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxPeerErrorBody)).Decode(&reply)
	msg := fmt.Sprintf("%s: %s: status %d", c.node.Name, urlPath, resp.StatusCode)
	switch {
	case reply.Error != "":
		msg = fmt.Sprintf("%s: %s (%d)", c.node.Name, reply.Error, resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound:
		msg = fmt.Sprintf("%s needs a newer squirrel: its agent doesn't know %s", c.node.Name, urlPath)
	}
	refused := &peerStatusError{status: resp.StatusCode, msg: msg}
	if endsRestore(refused) || refusesOneFile(resp.StatusCode) {
		return refused
	}
	return fmt.Errorf("%w: %w", errNodeTransfer, refused)
}

// refusesOneFile reports whether status answers for the asked file alone: the
// other machine doesn't have it, or can't read it.
func refusesOneFile(status int) bool {
	return status == http.StatusGone || status == http.StatusUnprocessableEntity
}
