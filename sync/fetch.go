package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// FetchResult is what a sync with a machine brought from there. An index run
// after the push lists the files.
type FetchResult struct {
	// Taken names the files, for a dry run those it would bring.
	Taken  []string
	Bytes  int64
	DryRun bool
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
// although every upload arrived: a fetch that failed, or old copies the machine
// has newer versions of. It is empty where neither does.
func (r Report) WhyPartial() string {
	var why []string
	if failed := r.Fetch.Failed; len(failed) > 0 {
		why = append(why, fmt.Sprintf("%d fetch(es) from %s failed: %s", len(failed), r.Destination, strings.TrimPrefix(failed[0].Object+": "+failed[0].Message, ": ")))
	}
	if n := len(r.NodeBehind); n > 0 {
		why = append(why, fmt.Sprintf("%s has a newer version of %d file(s), such as %s", r.Destination, n, firstNames(r.NodeBehind)))
	}
	if r.Fetch.Unlisted != "" {
		why = append(why, "the fetched files are not listed yet: "+r.Fetch.Unlisted)
	}
	return strings.Join(why, "; ")
}

// listFetched indexes the folder after a sync which brought files, so that one
// deleted or renamed from now on counts as known and is not fetched again. The
// sync's run has ended by then: the files need the next push before they count
// as sent.
func listFetched(ctx context.Context, s *store.Store, vol *config.Volume, volID int64, rep *Report) {
	if rep.Fetch.DryRun || len(rep.Fetch.Taken) == 0 {
		return
	}
	listed, err := index.Index(ctx, s, vol.Path, index.Options{Name: vol.Name, Shallow: true})
	if err == nil && listed.Errors > 0 {
		err = everyFileListed(ctx, s, volID, rep.Fetch.Taken, listed)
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

// nodeFetch takes the files a machine holds at paths this index has never had
// a file at. It writes them into the folder, and nothing into the index.
type nodeFetch struct {
	*nodeSyncDriver
	placer restorePlacer
	names  folderNames
}

// fetchNew brings the machine's new files. Whatever goes wrong is on the
// report, and the push goes on.
func (d *nodeSyncDriver) fetchNew() {
	f := &nodeFetch{nodeSyncDriver: d, names: newFolderNames(d.vol.Path)}
	f.placer = restorePlacer{target: d.vol.Path, runID: d.report.RunID, landed: map[string]string{}, reserve: f.reserve}
	d.report.Fetch.DryRun = d.opts.DryRun
	if err := f.run(); err != nil {
		f.fail("", err)
	}
}

// run keeps offloads, restores and other fetches out of the folder until every
// file is here. Index runs and received syncs wait only while one file gets its
// place.
func (f *nodeFetch) run() error {
	listed, err := f.list()
	if err != nil || len(listed) == 0 {
		return err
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
	err = f.takeAll(listed)
	if errors.Is(err, store.ErrVolumeLocked) {
		f.report.Fetch.Stopped = store.ErrVolumeLocked.Error()
		return nil
	}
	return err
}

// folderWait is how long a fetch waits for an index run or a received sync to
// let go of the folder.
var folderWait = 5 * time.Minute

// reserve keeps index runs and received syncs out of the folder, for a file that
// is about to take rel, until release is called.
func (f *nodeFetch) reserve(rel string) (release func(), err error) {
	folder, err := f.waitForFolder()
	if err != nil {
		return nil, err
	}
	known, err := f.everListed(rel)
	if err == nil && known {
		err = errListedSince
	}
	if err != nil {
		return nil, errors.Join(err, folder.Close())
	}
	return func() { _ = folder.Close() }, nil
}

func (f *nodeFetch) waitForFolder() (io.Closer, error) {
	for end := time.Now().Add(folderWait); ; {
		folder, err := f.store.LockVolume(f.volID)
		if !errors.Is(err, store.ErrVolumeLocked) || time.Now().After(end) {
			return folder, err
		}
		select {
		case <-f.ctx.Done():
			return nil, f.ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// list walks the machine's folders level by level, into those which differ from
// this index, and returns their files at paths new to it.
func (f *nodeFetch) list() ([]peerFile, error) {
	var listed []peerFile
	for level := []string{""}; len(level) > 0; {
		var next []string
		for asked := range slices.Chunk(level, syncproto.MaxFoldersPerRequest) {
			resp, err := f.askFolders(asked)
			if err != nil {
				return nil, err
			}
			files, err := f.newFiles(resp.Files)
			if err != nil {
				return nil, err
			}
			listed = append(listed, files...)
			children, err := f.differingChildren(resp.Folders)
			if err != nil {
				return nil, err
			}
			next = append(next, children...)
		}
		level = next
	}
	return listed, nil
}

func (f *nodeFetch) askFolders(paths []string) (syncproto.FilesResponse, error) {
	self, err := f.selfName()
	if err != nil {
		return syncproto.FilesResponse{}, err
	}
	req := syncproto.FilesRequest{Volume: f.vol.Name, Node: self, ProtocolVersion: syncproto.ProtocolVersionFetch}
	for _, p := range paths {
		known, err := f.store.HeldShallowHash(f.ctx, f.volID, p)
		if err != nil {
			return syncproto.FilesResponse{}, err
		}
		req.Folders = append(req.Folders, syncproto.KnownFolder{Path: p, KnownHex: hex.EncodeToString(known)})
	}
	return f.client.files(f.ctx, req)
}

// differingChildren names the child folders which this index lacks or knows
// other contents of. Two machines without a digest for one count as differing.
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
			if child.DeepHex == "" || child.DeepHex != hex.EncodeToString(local.DeepBlake3) {
				out = append(out, rel)
			}
		}
	}
	return out, nil
}

// folderViewName is the file in which a Mac keeps how it shows a folder.
const folderViewName = ".DS_Store"

// newFiles are the listed files at whose paths this index has no row. A Mac's
// view of a folder stays with that Mac.
func (f *nodeFetch) newFiles(entries []syncproto.FileEntry) ([]peerFile, error) {
	var out []peerFile
	for _, e := range entries {
		file, err := peerFileOf(f.node.Name, e)
		if err != nil {
			return nil, err
		}
		known, err := f.everListed(file.rel)
		if err != nil {
			return nil, err
		}
		if !known && path.Base(file.rel) != folderViewName {
			out = append(out, file)
		}
	}
	return out, nil
}

func (f *nodeFetch) everListed(rel string) (bool, error) {
	rows, err := f.store.ListHistoryByPath(f.ctx, f.volID, rel)
	if err != nil {
		return false, fmt.Errorf("look up %s: %w", rel, err)
	}
	return len(rows) > 0, nil
}

// takeAll fetches each file that has a place here. A failure costs its own
// file, unless nothing after it can succeed.
func (f *nodeFetch) takeAll(listed []peerFile) error {
	inARow := 0
	for _, file := range listed {
		if err := f.ctx.Err(); err != nil {
			return err
		}
		err := f.take(file)
		if endsRestore(err) || errors.Is(err, store.ErrVolumeLocked) {
			return fmt.Errorf("fetch %s: %w", file.rel, err)
		}
		if err != nil {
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

func (f *nodeFetch) take(file peerFile) error {
	known, err := f.everListed(file.rel)
	if err != nil || known {
		return err
	}
	why, err := f.whyLeft(file)
	if err != nil {
		return err
	}
	if why != nil {
		f.leave(file.rel, why)
		return nil
	}
	n := file.size
	if !f.opts.DryRun {
		n, err = f.client.fetchInto(f.ctx, f.vol.Name, file, &f.placer)
		if errors.Is(err, errListedSince) {
			f.leave(file.rel, errListedSince)
			return nil
		}
		if err != nil {
			return err
		}
	}
	f.names.add(file.rel)
	f.report.Fetch.Taken = append(f.report.Fetch.Taken, file.rel)
	f.report.Fetch.Bytes += n
	return nil
}

var (
	errUnsafePath  = errors.New("a sync must not write this path")
	errFreedHere   = errors.New("its content was offloaded from this machine at another path")
	errListedSince = errors.New("the index has listed a file here since the fetch began")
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
	return f.names.taken(file.rel)
}

func (f *nodeFetch) leave(rel string, why error) {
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
