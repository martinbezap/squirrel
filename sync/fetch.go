package sync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// FetchResult is what a sync with a machine brought from there. An index run
// after the push lists the files.
type FetchResult struct {
	// Taken names the new files and Replaced those which got the machine's later
	// version, for a dry run those it would bring.
	Taken    []string
	Replaced []string
	// Removed names the files which left this machine because they were deleted on
	// another one, for a dry run those that would.
	Removed []string
	Bytes   int64
	DryRun  bool
	// KeptBytes are the bytes of the versions this sync moved to the folder's
	// .squirrel-history, and KeptNote says how long they stay there. It is empty
	// where keep_replaced_for is zero.
	KeptBytes int64
	KeptNote  string
	// Returned names each file that a program wrote into after a sync had set it
	// aside, as it is in the folder again.
	Returned []string
	// Left names each file that stays on the other machine alone on purpose,
	// and why.
	Left []FailedFile
	// Failed names each file that could not be fetched. A failure of the whole
	// fetch has no Object.
	Failed []FailedFile
	// Stopped says what else worked on the folder, where the fetch gave way to it.
	Stopped string
	// Unlisted says why the index doesn't list the taken files yet, where that is
	// so.
	Unlisted string
}

// WhyPartial says what keeps a sync with a machine from counting as complete
// although every upload arrived: a fetch that failed, old copies the machine has
// newer versions of or deleted, or files edited on both. Deletions that wait are
// named too. It is empty where there is none of these.
func (r Report) WhyPartial() string {
	var why []string
	if failed := r.Fetch.Failed; len(failed) > 0 {
		why = append(why, fmt.Sprintf("%d fetch(es) from %s failed: %s", len(failed), r.Destination, strings.TrimPrefix(failed[0].Object+": "+failed[0].Message, ": ")))
	}
	if n := len(r.NodeBehind); n > 0 {
		why = append(why, fmt.Sprintf("%s has a newer version of %d file(s), such as %s", r.Destination, n, firstNames(r.NodeBehind)))
	}
	if ignored := r.WhyIgnored(); ignored != "" {
		why = append(why, ignored)
	}
	if n := len(r.NodeConflicts); n > 0 {
		what := "were edited here and on another machine"
		if slices.ContainsFunc(r.NodeConflicts, func(c NodeConflict) bool { return c.Archived }) {
			what = "differ from the version on " + r.Destination
		}
		why = append(why, fmt.Sprintf("%d file(s) %s, such as %q: both versions are kept", n, what, r.NodeConflicts[0].Path))
	}
	if n := len(r.Deletions.Outdated); n > 0 {
		why = append(why, fmt.Sprintf("%d file(s) were deleted on another machine, such as %s: the next sync removes them", n, firstNames(r.Deletions.Outdated)))
	}
	if stay := r.Deletions.Staying; len(stay) > 0 {
		why = append(why, fmt.Sprintf("%d file(s) were deleted on another machine and stay here, such as %s: %s", len(stay), stay[0].Object, stay[0].Message))
	}
	if len(r.Deletions.Waiting) > 0 {
		why = append(why, r.Deletions.WhyWaiting(r.Volume))
	}
	if r.Fetch.Unlisted != "" {
		why = append(why, "the fetched files are not listed yet: "+r.Fetch.Unlisted)
	}
	return strings.Join(why, "; ")
}

// WhyIgnored says which file names the machine ignores, of those this one sent,
// and is empty where there are none.
func (r Report) WhyIgnored() string {
	if len(r.NodeIgnored) == 0 {
		return ""
	}
	names := make([]string, len(r.NodeIgnored))
	for i, p := range r.NodeIgnored {
		names[i] = path.Base(p)
	}
	slices.Sort(names)
	return fmt.Sprintf("%s ignores the name %s and didn't take %d file(s): ignored_names has to be the same on both machines",
		r.Destination, Printable(strings.Join(slices.Compact(names), ", ")), len(names))
}

// listFetched indexes the folder after a sync which changed files in it, so that
// one deleted or renamed from now on counts as known and is not fetched again, and
// that the history lists what was set aside. The sync's run has ended by then: the
// files need the next push before they count as sent.
func listFetched(ctx context.Context, s *store.Store, vol *config.Volume, volID int64, rep *Report) {
	changed := slices.Concat(rep.Fetch.Taken, rep.Fetch.Replaced, rep.Fetch.Returned)
	for _, c := range rep.NodeConflicts {
		if c.Renamed {
			changed = append(changed, c.KeptAs)
		}
	}
	if rep.Fetch.DryRun || len(changed)+len(rep.Fetch.Removed) == 0 {
		return
	}
	listed, err := index.Index(ctx, s, vol.Path, index.Options{Name: vol.Name, Shallow: true, Ignored: vol.Ignored})
	rep.LossWarning = listed.LossWarning(vol.Name)
	if err == nil && listed.Errors > 0 {
		err = everyFileListed(ctx, s, volID, changed, listed)
	}
	if err != nil {
		rep.Fetch.Unlisted = err.Error()
	}
}

// everyFileListed fails where an index run which met errors left one of these
// files without a row.
func everyFileListed(ctx context.Context, s *store.Store, volID int64, paths []string, listed index.Report) error {
	for _, rel := range paths {
		rows, err := s.ListHistoryByPath(ctx, volID, rel)
		if err != nil {
			return fmt.Errorf("look up %s: %w", rel, err)
		}
		if len(rows) == 0 {
			return fmt.Errorf("the index run %d left out %s, and met errors such as: %w", listed.RunID, rel, listed.ErrorList[0])
		}
	}
	return nil
}

// nodeFetch brings what a machine has and this one lacks: the files at paths new
// to this index, and the later versions of files which are unchanged here since
// both machines had them. It removes the files which were deleted elsewhere.
type nodeFetch struct {
	*nodeSyncDriver
	placer restorePlacer
	names  folderNames
	disk   *deletions.Disk
	// keeper is set where other machines sync to this one, which then loses no file
	// to a deletion for good.
	keeper bool
	// compared is set once the two machines have told each other apart from an
	// index that went back in time.
	compared bool
	// only, where set, names the paths to bring.
	only map[string]bool
	// remove are the files list found deleted on the machine and not here, replace
	// and take those to bring. agreed are the files which both machines have, and
	// deleted those which both know as deleted.
	remove, replace, take []peerFile
	agreed, deleted       []store.AgreedFile
	// recorded is set once a file left the index.
	recorded bool
	// lacking are the archived files which are offloaded or missing here, and for
	// which the machine lists other content, each with the content here.
	lacking []syncproto.HeldFile
}

// fetch brings the machine's new files and later versions. What goes wrong with
// them is on the report, and the push goes on. Before the two indexes were
// compared no push is safe, and that is the error.
func (d *nodeSyncDriver) fetch() error {
	f := d.newFetch()
	d.report.Fetch.DryRun = d.opts.DryRun
	err := f.run()
	if err != nil && !f.compared {
		return err
	}
	if err != nil {
		f.fail("", err)
	}
	return nil
}

func (d *nodeSyncDriver) newFetch() *nodeFetch {
	f := &nodeFetch{nodeSyncDriver: d, names: newFolderNames(d.vol.Path), disk: deletions.NewDisk(d.vol.Path)}
	f.placer = restorePlacer{target: d.vol.Path, runID: d.report.RunID, landed: map[string]string{}}
	return f
}

// run keeps offloads, restores and other fetches out of the folder until every
// file is here. Index runs and received syncs wait only while one file gets its
// place.
func (f *nodeFetch) run() error {
	if f.only == nil {
		if err := f.prepare(); err != nil {
			return err
		}
	}
	if err := f.list(); err != nil {
		return err
	}
	f.warnWrittenOver()
	if len(f.remove)+len(f.replace)+len(f.take) == 0 {
		return nil
	}
	if !f.opts.DryRun {
		lock, err := f.store.LockOffload(f.volID)
		if errors.Is(err, store.ErrOffloadRunning) {
			f.report.Fetch.Stopped = err.Error()
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	err := f.bringAll(f.remove, f.removeDeleted, f.staysHere)
	if err == nil {
		err = f.bringAll(f.replace, f.bringLater, f.leave)
	}
	if err == nil {
		err = f.bringAll(f.take, f.bringNew, f.leave)
	}
	if (f.recorded || len(f.report.Fetch.Replaced) > 0) && !f.opts.DryRun {
		err = errors.Join(err, f.store.FillUnknownFolderHashes(f.ctx, f.volID, f.report.RunID))
	}
	if errors.Is(err, store.ErrVolumeLocked) {
		f.report.Fetch.Stopped = store.ErrVolumeLocked.Error()
		return nil
	}
	return err
}

// folderWait is how long a sync waits for an index run or a received sync to let
// go of the folder.
var folderWait = 5 * time.Minute

func (d *nodeSyncDriver) waitForFolder() (io.Closer, error) {
	for end := time.Now().Add(folderWait); ; {
		folder, err := d.store.LockVolume(d.volID)
		if !errors.Is(err, store.ErrVolumeLocked) || time.Now().After(end) {
			return folder, err
		}
		select {
		case <-d.ctx.Done():
			return nil, d.ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// list walks the machine's folders level by level, into those which differ from
// this index, and sorts out their files.
func (f *nodeFetch) list() error {
	for level := []string{""}; len(level) > 0; {
		var next []string
		for asked := range slices.Chunk(level, syncproto.MaxFoldersPerRequest) {
			resp, err := f.askFolders(asked)
			if err != nil {
				return err
			}
			for _, e := range resp.Files {
				if err := f.sortOut(e); err != nil {
					return err
				}
			}
			for _, e := range resp.Deleted {
				if err := f.sortOutDeleted(e); err != nil {
					return err
				}
			}
			children, err := f.differingChildren(resp.Folders)
			if err != nil {
				return err
			}
			next = append(next, children...)
		}
		level = next
	}
	if f.opts.DryRun {
		return nil
	}
	if err := f.store.AgreeDeleted(f.ctx, f.peer(), f.deleted); err != nil {
		return err
	}
	return f.store.Agree(f.ctx, f.peer(), f.agreed)
}

// askFolders asks for the folders at paths. The files of one whose digest is the
// same on both machines are agreed.
func (f *nodeFetch) askFolders(paths []string) (syncproto.FilesResponse, error) {
	self, err := f.selfName()
	if err != nil {
		return syncproto.FilesResponse{}, err
	}
	req := syncproto.FilesRequest{Volume: f.vol.Name, Node: self, ProtocolVersion: syncproto.ProtocolVersion}
	held := map[string][]store.FileRow{}
	for _, p := range paths {
		if held[p], err = f.store.ListHeldInFolder(f.ctx, f.volID, p); err != nil {
			return syncproto.FilesResponse{}, err
		}
		req.Folders = append(req.Folders, syncproto.KnownFolder{Path: p, KnownHex: hex.EncodeToString(store.HeldShallowHash(held[p]))})
	}
	resp, err := f.client.files(f.ctx, req)
	if err != nil {
		return resp, err
	}
	if !f.compared {
		if err := f.takeMode(resp); err != nil {
			return resp, err
		}
		if err := f.compareIndexes(resp); err != nil {
			return resp, err
		}
		f.compared = true
	}
	for i, folder := range resp.Folders {
		if i < len(req.Folders) && folder.Present && folder.Path == req.Folders[i].Path && folder.ShallowHex == req.Folders[i].KnownHex {
			for _, row := range held[folder.Path] {
				f.agree(row)
			}
		}
	}
	return resp, nil
}

// agree notes that both machines have the version of row. A present file has to be on
// the disk: an older index lists files that were offloaded since.
func (f *nodeFetch) agree(row store.FileRow) {
	if row.Status == store.StatusPresent && !f.onDisk(row.Path) {
		return
	}
	f.agreed = append(f.agreed, store.AgreedFile{Path: row.Path, Blake3: row.Blake3})
}

func (f *nodeFetch) onDisk(rel string) bool {
	info, err := os.Lstat(f.localPath(rel))
	return err == nil && info.Mode().IsRegular()
}

// compareIndexes forgets what the two machines agreed on where the index of one
// went back to a time before their last sync. An older index of this machine also
// misses which files were deleted and put back since.
func (f *nodeFetch) compareIndexes(resp syncproto.FilesResponse) error {
	wentBack, peerWentBack, err := olderThanLastSync(f.ctx, f.store, f.peer(), resp.LastSentRun, resp.LastReceivedRun)
	if err != nil {
		return err
	}
	wentBack = wentBack || resp.LastReceivedRun != 0 && resp.LastSentRun >= f.report.RunID
	if !wentBack && !peerWentBack {
		return nil
	}
	f.report.Warnings = append(f.report.Warnings, fmt.Sprintf("the index of this machine or of %s is older than their last sync: "+
		"a file which differs on the two is kept twice", f.node.Name))
	if f.opts.DryRun {
		f.agreesOnNothing = true
		return nil
	}
	if wentBack {
		return f.store.ForgetSharedState(f.ctx, f.volID)
	}
	return f.store.ForgetAgreed(f.ctx, f.peer())
}

// olderThanLastSync reports whether this index, or the peer's, lacks the last
// sync which the peer got from this machine, by the two numbers of that run.
func olderThanLastSync(ctx context.Context, s *store.Store, peer store.Peer, sent, received int64) (own, peers bool, err error) {
	known, err := s.PushedAs(ctx, peer, sent, received)
	if err != nil {
		return false, false, err
	}
	last, err := s.LatestPeerRun(ctx, peer)
	return received != 0 && !known, last > received, err
}

// differingChildren names the child folders which this index lacks or knows
// other contents of. Two machines without a digest for one count as differing.
// The files of the others are agreed.
func (f *nodeFetch) differingChildren(folders []syncproto.FolderDigest) ([]string, error) {
	var out []string
	for _, folder := range folders {
		for _, child := range folder.Children {
			rel := path.Join(folder.Path, child.Name)
			if isReservedFolderPath(rel) {
				continue
			}
			if path.Base(rel) != child.Name || !restorablePath(rel) {
				f.leave(rel, errUnsafePath)
				continue
			}
			local, err := f.store.GetFolderByPath(f.ctx, f.volID, rel)
			if err != nil && !store.IsNotFound(err) {
				return nil, fmt.Errorf("local folder %q: %w", rel, err)
			}
			same := child.DeepHex != "" && child.DeepHex == hex.EncodeToString(local.DeepBlake3)
			if same {
				if same, err = f.agreeBelow(rel, local.DeepBlake3); err != nil {
					return nil, err
				}
			}
			if !same {
				out = append(out, rel)
			}
		}
	}
	return out, nil
}

// agreeBelow notes every file of a folder which is the same on both machines. It
// reports false where the folder needs a look all the same: this machine offloaded a
// file there, which the other one had and doesn't have any more.
func (f *nodeFetch) agreeBelow(folder string, deep []byte) (bool, error) {
	if freed, err := f.store.FreedAndAgreed(f.ctx, f.peer(), folder); err != nil || freed {
		return false, err
	}
	files, err := f.store.ListUnagreedBelow(f.ctx, f.peer(), folder, deep)
	for _, file := range files {
		if f.onDisk(file.Path) {
			f.agreed = append(f.agreed, file)
		}
	}
	return true, err
}

// sortOut puts one file of the machine's list where it belongs.
func (f *nodeFetch) sortOut(e syncproto.FileEntry) error {
	file, err := peerFileOf(f.node.Name, e)
	if err != nil || f.vol.Ignored.Has(file.rel) || sqlitefiles.WalOrShm(file.rel) || f.only != nil && !f.only[file.rel] {
		return err
	}
	what, here, err := f.decide(file)
	gone := here.Status == store.StatusOffloaded || here.Status == store.StatusMissing
	if gone && f.mode.Archived(file.rel) && !bytes.Equal(here.Blake3, file.digest) {
		f.lacking = append(f.lacking, syncproto.HeldFile{Path: file.rel, Blake3Hex: hex.EncodeToString(here.Blake3)})
	}
	switch what {
	case fetchNew:
		f.take = append(f.take, file)
	case fetchLater:
		f.replace = append(f.replace, file)
	case fetchAgreed:
		here.Path, here.Blake3 = file.rel, file.digest
		f.agree(here)
	}
	return err
}

// warnWrittenOver asks the machine about the lacking files, and warns of those
// which other content was written over there.
func (f *nodeFetch) warnWrittenOver() {
	if len(f.lacking) == 0 {
		return
	}
	answers, err := f.client.held(f.ctx, syncproto.HeldRequest{Volume: f.vol.Name, NotWrittenOver: true, Files: f.lacking})
	if err == nil && len(answers) != len(f.lacking) {
		err = fmt.Errorf("it answered for %d of %d files", len(answers), len(f.lacking))
	}
	if err != nil {
		f.fail("", fmt.Errorf("ask %s which originals it was changed over: %w", f.node.Name, err))
		return
	}
	var over []string
	for i, a := range answers {
		if a.Why == syncproto.HeldWhyWrittenOver {
			over = append(over, f.lacking[i].Path)
		}
	}
	if len(over) == 1 {
		f.report.Warnings = append(f.report.Warnings, fmt.Sprintf("%s was changed on %s itself, and the version that was offloaded or removed here "+
			"is no longer at that name there. A machine that still has it sends it back with its next sync.", Printable(over[0]), f.node.Name))
		return
	}
	warnFiles(f.report, over, "%[2]d files were changed on %[1]s itself, and the versions that were offloaded or removed here "+
		"are no longer at those names there, such as %[3]s. A machine that still has them sends them back with its next sync.")
}

// bringAll brings each file. A failure costs its own file, unless nothing after
// it can succeed.
func (f *nodeFetch) bringAll(files []peerFile, bring func(peerFile) error, stay func(rel string, why error)) error {
	inARow := 0
	for _, file := range files {
		if err := f.ctx.Err(); err != nil {
			return err
		}
		err := bring(file)
		var stays staysError
		switch {
		case errors.As(err, &stays):
			stay(file.rel, stays)
		case endsRestore(err) || errors.Is(err, store.ErrVolumeLocked):
			return fmt.Errorf("fetch %s: %w", file.rel, err)
		case err != nil:
			f.fail(file.rel, err)
		}
		if inARow++; !errors.Is(err, errNodeTransfer) {
			inARow = 0
		}
		if inARow == maxConsecutiveUploadFailures {
			return fmt.Errorf("%d transfers in a row failed, giving up: %w", inARow, err)
		}
	}
	return nil
}

// bringNew takes a file for which there is a place here.
func (f *nodeFetch) bringNew(file peerFile) error {
	if why, err := f.whyLeft(file); err != nil || why != nil {
		return cmp.Or(err, error(staysError{why}))
	}
	n, err := f.download(file, fetchNew, func(_ store.FileRow, place func() error) error { return place() })
	if err != nil {
		return err
	}
	f.names.add(file.rel)
	f.report.Fetch.Taken = append(f.report.Fetch.Taken, file.rel)
	f.report.Fetch.Bytes += n
	return nil
}

// download gives file its place through enter, which gets the row of the version
// here, and records it. The folder is held until enter returns. It refuses where
// decide no longer answers want.
func (f *nodeFetch) download(file peerFile, want fetchAction, enter func(here store.FileRow, place func() error) error) (int64, error) {
	if f.opts.DryRun {
		return file.size, nil
	}
	still := func() (store.FileRow, error) {
		what, here, err := f.decide(file)
		if err == nil && what != want {
			err = staysError{errListedSince}
		}
		return here, err
	}
	f.placer.enter = func(rename func() error) error {
		folder, err := f.waitForFolder()
		if err != nil {
			return err
		}
		defer func() { _ = folder.Close() }()
		here, err := still()
		if err != nil {
			return err
		}
		return enter(here, func() error {
			if err := rename(); err != nil {
				return err
			}
			if err := f.markReplaced(here, file.rel); err != nil {
				return err
			}
			return f.store.RecordFetched(f.ctx, f.report.RunID, f.peer(), store.AgreedFile{Path: file.rel, Blake3: file.digest})
		})
	}
	return f.client.fetchInto(f.ctx, f.vol.Name, file, &f.placer)
}

// markReplaced records an archived file which a later version took the place of as
// deleted on purpose, as an archive has a later version only after that. A sync from
// here to a hub which still has the old one then says so.
func (f *nodeFetch) markReplaced(here store.FileRow, rel string) error {
	if here.Status != store.StatusPresent || !f.mode.Archived(rel) {
		return nil
	}
	return f.store.MarkDeleted(f.ctx, f.volID, f.report.RunID, store.AgreedFile{Path: rel, Blake3: here.Blake3})
}

// staysError says why a file stays on the other machine alone, or a deleted one here.
type staysError struct{ error }

func (e staysError) Unwrap() error { return e.error }

var (
	errUnsafePath  = errors.New("a sync must not write this path")
	errFreedHere   = errors.New("its content was offloaded from this machine at another path")
	errListedSince = errors.New("the index has listed another file here since the fetch began")
	errEditedHere  = errors.New("the file here was edited since the last index run")
)

// whyLeft is the reason not to take file, nil where it has a place here.
func (f *nodeFetch) whyLeft(file peerFile) (why, err error) {
	if !restorablePath(file.rel) {
		return errUnsafePath, nil
	}
	rows, err := f.store.GetByBlake3(f.ctx, file.digest)
	if err != nil {
		return nil, fmt.Errorf("look up the content of %s: %w", file.rel, err)
	}
	if slices.ContainsFunc(rows, func(row store.FileWithVolume) bool {
		return row.File.VolumeID == f.volID && row.File.Status == store.StatusOffloaded
	}) {
		return errFreedHere, nil
	}
	if err := sqlitefiles.InUse("", f.localPath(file.rel)); err != nil {
		return err, nil
	}
	return f.names.taken(file.rel)
}

func (f *nodeFetch) leave(rel string, why error) {
	if f.only != nil && !f.only[rel] {
		return
	}
	f.report.Fetch.Left = append(f.report.Fetch.Left, FailedFile{Object: rel, Message: why.Error()})
}

func (f *nodeFetch) fail(rel string, err error) {
	f.report.Fetch.Failed = append(f.report.Fetch.Failed, FailedFile{Object: rel, Message: err.Error()})
}

// ignoreMissing is err, or nil where it says that nothing is there.
func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
