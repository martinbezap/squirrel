package index

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/runevents"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

type Options struct {
	// Name pins the volume name in the DB so it matches what config
	// declares. When empty, the volume name is derived from the path
	// basename (the historical, pre-config behaviour). New callers should
	// always set it; legacy callers and tests may leave it blank.
	Name string
	// Shallow: skip rehashing if (size, mtime) match the stored row.
	Shallow bool
	// DryRun: do not write to the database; only compute and report.
	DryRun bool
	// Ignored are file names the run doesn't list, and whose entries it takes
	// out of the index. What Squirrel's own folders list already stays listed.
	Ignored pathselect.Names
	// Workers: number of hashing goroutines. 0 means runtime.NumCPU().
	Workers int
	// QueueDepth: maximum pending entries between walker and workers. 0 means 4 * Workers.
	QueueDepth int
	// OnRunID, if non-nil, is invoked once the runs row has been
	// allocated by BeginRun. Never invoked in DryRun mode (no row is
	// written).
	OnRunID func(runID int64)
	// Progress, if non-nil, receives in-flight progress events from
	// the collector. The callback is invoked synchronously from the
	// collector goroutine; callers must keep it cheap (non-blocking
	// send into a channel is the canonical shape). nil means no-op.
	Progress func(runevents.Progress)
}

type Report struct {
	Added     int
	Modified  int
	Unchanged int
	Missing   int
	// Lost names the files of those counted as Missing which count as lost
	// (store.MarkLost), in a folder which other machines sync to.
	Lost []string
	// UnfinishedRestore is volmark.UnfinishedRestore of the folder. Where it is
	// set, the run records no file as missing.
	UnfinishedRestore string
	// Errors is the count of per-file errors encountered during the walk.
	Errors int
	// ErrorList contains the actual errors. Callers (CLI, tests) decide how
	// to surface them; this package never writes to os.Stderr directly.
	ErrorList []error
	// Unread are the paths, from the folder's root, which the run could not
	// read. A file or folder which vanished while the run worked is left out.
	Unread []string
	// RunID is the runs.id this invocation wrote to. Zero in DryRun mode
	// (which never inserts a row). Exposed so callers can correlate
	// the report with a runs row without a follow-up lookup.
	RunID int64
}

// SawFiles reports whether the walk observed any live file (added,
// modified, or unchanged). Zero across all three means the tree held no
// regular files this run — an empty or wrong-mounted volume path, which
// callers surface as a warning on first index since it is otherwise
// indistinguishable from a healthy no-op (friction F8). This package never
// writes to stderr, so the decision is returned rather than printed.
func (r Report) SawFiles() bool { return r.Added+r.Modified+r.Unchanged > 0 }

// ErrAlreadyRunning is returned from Index when store.BeginIndexRunIfClear
// refuses to start because another index run, or an audit walk an older version
// left running, is in flight against the same volume. Callers can errors.As
// against this type to distinguish a polite refusal (the other run is still
// progressing — don't log as error, don't synthesise a failed row) from a real
// failure.
type ErrAlreadyRunning struct {
	Volume  string
	Blocker store.Run
}

func (e *ErrAlreadyRunning) Error() string {
	return fmt.Sprintf("index of %s refused: %s already running (run=%d, started %s); wait until it has ended, or end its process, then run the command again",
		e.Volume, e.Blocker.Kind, e.Blocker.ID,
		time.Unix(0, e.Blocker.StartedAtNs).UTC().Format(time.RFC3339))
}

type changeKind int

const (
	kindUnchanged changeKind = iota
	kindAdded
	kindModified
	// kindRetimed is unchanged content under a new time.
	kindRetimed
)

type workItem struct {
	absPath   string
	relPath   string
	sizeBytes int64
	mtimeNs   int64
}

type resultItem struct {
	row  store.FileRow
	kind changeKind
	// path is where err happened, from the folder's root.
	path string
	err  error
}

// LossWarning says which files of the volume the run found lost, empty where it
// found none.
func (r Report) LossWarning(volume string) string {
	if len(r.Lost) == 0 {
		return ""
	}
	more := ""
	if len(r.Lost) > 1 {
		more = fmt.Sprintf(" and %d more", len(r.Lost)-1)
	}
	return fmt.Sprintf("files of %s are gone from this disk without `squirrel delete`: %q%s. "+
		"A file of the folder comes back with the next sync of a machine that has it, an old version in .squirrel-history does not, "+
		"and `squirrel status` keeps the warning", volume, r.Lost[0], more)
}

// maxUnreadNames is how many paths an UnreadWarning names.
const maxUnreadNames = 3

// UnreadWarning says which paths the run could not read, empty where it read
// them all. It is the error text of a partial run.
func (r Report) UnreadWarning() string {
	if len(r.Unread) == 0 {
		return ""
	}
	sorted := slices.Sorted(slices.Values(r.Unread))
	names := make([]string, min(len(sorted), maxUnreadNames))
	for i := range names {
		names[i] = strconv.Quote(sorted[i])
	}
	list := strings.Join(names, ", ")
	if more := len(sorted) - len(names); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	if len(sorted) == 1 {
		return "couldn't read 1 path: " + list
	}
	return fmt.Sprintf("couldn't read %d paths: %s", len(sorted), list)
}

// Index walks root, hashes regular files, and updates s. Paths are stored
// relative to root; the volume for root is resolved (or created) up front and
// then referenced by ID on every row. Each non-dry-run invocation creates a
// row in the runs table that is finalised to 'success' / 'partial' / 'failed'
// before Index returns.
func Index(ctx context.Context, s *store.Store, root string, opts Options) (report Report, err error) {
	idx, err := newIndexer(ctx, s, root, opts)
	if err != nil {
		return Report{}, err
	}
	defer idx.unlock()
	if err := idx.beginRun(); err != nil {
		return Report{}, err
	}
	defer func() { idx.finishRun(&report, err) }()
	if err = idx.ensureMarker(); err != nil {
		return report, err
	}
	if idx.unfinishedRestore, err = volmark.UnfinishedRestore(idx.absRoot); err != nil {
		return report, err
	}
	if opts.OnRunID != nil && idx.runID != 0 {
		opts.OnRunID(idx.runID)
	}

	idx.startWorkers()
	idx.startWalker()

	if report, err = idx.collect(); err != nil {
		return report, err
	}
	if err = idx.waitForWalker(); err != nil {
		return report, err
	}
	if err = idx.retireIgnored(); err != nil {
		return report, err
	}
	if err = idx.finalizeMissing(&report); err != nil {
		return report, err
	}
	return report, nil
}

// indexer holds the state of one Index() invocation. It owns the worker pool,
// the walker goroutine, and the channels connecting them.
type indexer struct {
	ctx          context.Context
	store        *store.Store
	absRoot      string
	volumeID     int64
	volumeExists bool
	opts         Options
	startedAtNs  int64
	// unfinishedRestore is volmark.UnfinishedRestore as the walk began.
	unfinishedRestore string
	// runID is the row in the runs table for this invocation. Zero in DryRun
	// mode; non-dry-run callers must always have a valid run.
	runID int64

	workers int
	work    chan workItem
	results chan resultItem

	workerWG  sync.WaitGroup
	walkErrCh chan error

	// seen is populated only in DryRun mode; finalizeMissing uses it to count
	// rows that exist in the DB but were not encountered during the walk.
	seen map[string]struct{}

	// lock holds the folder for a run that writes.
	lock io.Closer

	// retired counts the entries of ignored names which left the index.
	retired int64

	// preloaded is the per-volume snapshot of live rows, loaded once at the
	// start of the run. Workers consult it instead of calling GetByPath per
	// file, which would funnel every lookup through the single shared sqlite
	// connection. nil only for DryRun runs against a never-indexed path
	// (where the volume row itself doesn't exist yet); a freshly-created
	// non-dry-run volume gets an empty, non-nil map.
	preloaded map[string]store.FileRow
}

func newIndexer(ctx context.Context, s *store.Store, root string, opts Options) (_ *indexer, err error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("stat root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("root %q is not a directory", absRoot)
	}

	workers := opts.Workers
	if workers <= 0 {
		// Each worker spends roughly half its wall time blocked on file
		// I/O and half hashing on CPU, so NumCPU workers leave NumCPU/2
		// cores idle on average. Doubling the count keeps the cores busy
		// (the hash phases interleave across workers) and increases the
		// NVMe in-flight read count, which APFS rewards.
		workers = 2 * runtime.NumCPU()
	}
	queueDepth := opts.QueueDepth
	if queueDepth <= 0 {
		queueDepth = workers * 4
	}

	vol, exists, err := resolveVolume(ctx, s, opts.Name, absRoot, opts.DryRun)
	if err != nil {
		return nil, err
	}
	var lock io.Closer
	if !opts.DryRun {
		if lock, err = lockVolume(ctx, s, vol); err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				_ = lock.Close()
			}
		}()
	}

	if !opts.DryRun && opts.Name != "" {
		if err := refuseStrangeFolder(ctx, s, vol.ID, absRoot, opts.Name); err != nil {
			return nil, err
		}
	}

	idx := &indexer{
		ctx:          ctx,
		store:        s,
		absRoot:      absRoot,
		volumeID:     vol.ID,
		volumeExists: exists,
		opts:         opts,
		startedAtNs:  store.NowNs(),
		workers:      workers,
		work:         make(chan workItem, queueDepth),
		results:      make(chan resultItem, queueDepth),
		walkErrCh:    make(chan error, 1),
		lock:         lock,
	}
	if opts.DryRun {
		idx.seen = make(map[string]struct{})
	}
	if exists {
		preloaded, err := s.LoadVolumeIndex(ctx, vol.ID)
		if err != nil {
			return nil, fmt.Errorf("preload volume index: %w", err)
		}
		idx.preloaded = preloaded
	}
	return idx, nil
}

// beginRun records the start of this index run in the store, unless the
// indexer is operating in DryRun mode (which never touches the database).
// The resulting run id is what every per-row write is tagged with.
//
// Concurrency: BeginIndexRunIfClear is atomic — two concurrent indexers
// against the same volume cannot both pass this gate. The loser sees a
// non-nil blocker and returns ErrAlreadyRunning so callers can render a
// polite skip (scheduler) or a clear error (CLI).
func (i *indexer) beginRun() error {
	if i.opts.DryRun {
		return nil
	}
	id, blocker, err := i.store.BeginIndexRunIfClear(i.ctx, i.volumeID, i.opts.Shallow)
	if err != nil {
		return fmt.Errorf("begin run: %w", err)
	}
	if blocker != nil {
		return &ErrAlreadyRunning{Volume: i.opts.Name, Blocker: *blocker}
	}
	i.runID = id
	return nil
}

func (i *indexer) unlock() {
	if i.lock != nil {
		_ = i.lock.Close()
	}
}

// finishRun closes out the runs row for this invocation. It is a no-op in
// DryRun mode. The terminal status is derived from the fatal error (if any)
// and the unread paths: a fatal failure yields 'failed', a path which could not
// be read yields 'partial', and any other run yields 'success'. A fatal failure
// of a cancelled run yields 'aborted', which leaves its cadence window open.
//
// file_count is everything the walk considered; changed_count narrows that
// to the observations this run actually recorded — a new path, a path whose
// content was superseded, or a path that went missing. An all-unchanged
// re-index therefore reads as the no-op it is, instead of reporting the
// whole volume (#182).
//
// The row is written also after Ctrl-C has cancelled the run's context: a run
// left 'running' by a process that lives on holds back later runs on the volume.
func (i *indexer) finishRun(report *Report, fatalErr error) {
	report.RunID = i.runID
	if i.opts.DryRun || i.runID == 0 {
		return
	}
	status, errMsg := runStatus(report, fatalErr)
	if fatalErr != nil && i.ctx.Err() != nil {
		status = store.RunStatusAborted
	}
	fileCount := int64(report.Added + report.Modified + report.Unchanged)
	changed := int64(report.Added+report.Modified+report.Missing) + i.retired
	if err := i.store.FinishRunChanged(context.WithoutCancel(i.ctx), i.runID, status, errMsg, fileCount, changed); err != nil {
		// Surface as a per-run error rather than swallowing silently. The
		// outer caller has already accepted a report and a fatal error (if
		// any); we can only append.
		report.Errors++
		report.ErrorList = append(report.ErrorList, fmt.Errorf("finish run %d: %w", i.runID, err))
	}
}

func runStatus(report *Report, fatalErr error) (string, string) {
	if fatalErr != nil {
		return store.RunStatusFailed, fatalErr.Error()
	}
	if len(report.Unread) > 0 {
		return store.RunStatusPartial, report.UnreadWarning()
	}
	return store.RunStatusSuccess, ""
}

func (i *indexer) startWorkers() {
	for n := 0; n < i.workers; n++ {
		i.workerWG.Add(1)
		go i.worker()
	}
	go func() {
		i.workerWG.Wait()
		close(i.results)
	}()
}

func (i *indexer) worker() {
	defer i.workerWG.Done()
	// One scratch buffer per worker, reused for every file this worker
	// hashes. Allocating per-file made the resulting alloc traffic
	// (workers × files × bufsize) outweigh the syscall reduction the
	// bigger buffer was meant to buy.
	buf := make([]byte, hashReadBufferSize)
	for w := range i.work {
		i.results <- i.process(w, buf)
	}
}

func (i *indexer) startWalker() {
	go func() {
		defer close(i.work)
		// The trailing separator leads the walk through a folder which is a link.
		i.walkErrCh <- filepath.WalkDir(i.absRoot+string(filepath.Separator), i.visit)
	}()
}

// visit is the filepath.WalkDir callback. It filters entries we don't index
// and hands the rest off to the worker pool via the work channel.
func (i *indexer) visit(path string, d os.DirEntry, walkErr error) error {
	if walkErr != nil {
		i.sendErr(path, fmt.Errorf("walk %s: %w", path, walkErr))
		if d != nil && d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	if err := i.ctx.Err(); err != nil {
		return err
	}
	// The .squirrel-volume marker at the volume root is metadata, not
	// payload — indexing it would add a row to every volume, churn its
	// mtime on each ensureVolumeMarker rewrite, and silently propagate
	// the source's marker to destinations on sync. Skip it at walk
	// time so the index stays purely a record of user content. The same
	// holds for the file a killed write of the marker leaves.
	if !d.IsDir() && (d.Name() == volmark.MarkerName || d.Name() == volmark.TempName) && filepath.Dir(path) == i.absRoot {
		return nil
	}
	if d.IsDir() {
		return i.enterDir(path)
	}
	if !shouldIndex(d) || IsStagedRestore(d.Name()) {
		return nil
	}
	fi, err := d.Info()
	if err != nil {
		i.sendErr(path, fmt.Errorf("stat %s: %w", path, err))
		return nil
	}
	relPath, err := filepath.Rel(i.absRoot, path)
	if err != nil {
		i.sendErr(path, fmt.Errorf("rel %s: %w", path, err))
		return nil
	}
	relPath = filepath.ToSlash(relPath)
	if i.ignores(relPath) {
		return nil
	}
	return i.sendWork(workItem{
		absPath:   path,
		relPath:   relPath,
		sizeBytes: fi.Size(),
		mtimeNs:   fi.ModTime().UnixNano(),
	})
}

// ignores reports whether the run leaves the file at rel out.
func (i *indexer) ignores(rel string) bool {
	_, listed := i.preloaded[rel]
	return i.opts.Ignored.Has(rel) && (!listed || !strings.HasPrefix(rel, ".squirrel-"))
}

// retireIgnored takes the entries of ignored names out of the index, before the
// missing ones are looked for.
func (i *indexer) retireIgnored() error {
	if i.opts.DryRun {
		return nil
	}
	n, err := i.store.RetireNames(i.ctx, i.volumeID, i.runID, i.opts.Ignored)
	i.retired = n
	return err
}

// enterDir keeps the walk out of the folders that hold what the agent is
// receiving, or was receiving when it was killed.
func (i *indexer) enterDir(path string) error {
	_, received, err := ReceivedRun(i.ctx, i.store, i.volumeID, i.absRoot, path)
	if err != nil {
		i.sendErr(path, fmt.Errorf("look up the run of %s: %w", path, err))
		return filepath.SkipDir
	}
	if received || strings.HasPrefix(filepath.Base(path), volmark.ProbePrefix) {
		return filepath.SkipDir
	}
	return nil
}

var stagedRestoreName = regexp.MustCompile(`^\.squirrel-restore-[0-9]+$`)

// IsStagedRestore reports whether name is one of the temporary files a restore
// writes beside its target, which an interrupted restore leaves behind.
func IsStagedRestore(name string) bool {
	return stagedRestoreName.MatchString(name)
}

// shouldIndex reports whether the entry is a regular file (not a directory,
// not a symlink, not a device).
func shouldIndex(d os.DirEntry) bool {
	if d.IsDir() {
		return false
	}
	t := d.Type()
	return t&os.ModeSymlink == 0 && t.IsRegular()
}

// sendErr pushes a per-entry error into the results stream, respecting
// context cancellation so the walker can unwind cleanly.
func (i *indexer) sendErr(path string, err error) {
	if rel, relErr := filepath.Rel(i.absRoot, path); relErr == nil {
		path = filepath.ToSlash(rel)
	}
	select {
	case i.results <- resultItem{path: path, err: err}:
	case <-i.ctx.Done():
	}
}

// sendWork hands a work item to the worker pool, returning ctx.Err() if the
// context is cancelled. Returning the error stops the WalkDir traversal.
func (i *indexer) sendWork(w workItem) error {
	select {
	case i.work <- w:
		return nil
	case <-i.ctx.Done():
		return i.ctx.Err()
	}
}

// batchSize is the number of result rows the collector buffers before
// flushing a single store.ApplyIndexBatch transaction. Chosen empirically:
// large enough to amortise BeginTx/Commit/fsync across many ops, small
// enough that a fatal error in the middle of a run still surfaces quickly.
const batchSize = 256

// collect drains the results channel, updates the report, and writes to the
// store in batched transactions (or records seen paths for dry-run).
// Returns the partial report alongside any fatal write error.
func (i *indexer) collect() (Report, error) {
	report := Report{}
	batch := make([]store.IndexBatchEntry, 0, batchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := i.store.ApplyIndexBatch(i.ctx, i.runID, batch); err != nil {
			return fmt.Errorf("apply index batch: %w", err)
		}
		batch = batch[:0]
		return nil
	}
	progress := runevents.NewThrottle(i.opts.Progress, 500*time.Millisecond, 100)
	defer progress.Flush()
	var done, bytesDone int64
	for r := range i.results {
		if r.err != nil {
			report.Errors++
			report.ErrorList = append(report.ErrorList, r.err)
			if !i.vanished(r) {
				report.Unread = append(report.Unread, r.path)
			}
			continue
		}
		tally(&report, r.kind)
		done++
		// Message carries the just-processed relative path so an
		// interactive consumer can show what's in flight; BytesDone is
		// the running sum of processed file sizes (a rate/throughput
		// signal — for shallow-skipped files it counts the stored size,
		// not bytes re-read). Total stays zero: the indexer never stats
		// the whole tree up front, so no file/byte total is known here.
		bytesDone += r.row.SizeBytes
		progress.Emit(runevents.Progress{
			Stage:     runevents.StageHashing,
			Done:      done,
			BytesDone: bytesDone,
			Message:   r.row.Path,
		})
		if i.opts.DryRun {
			i.seen[r.row.Path] = struct{}{}
			continue
		}
		batch = append(batch, i.batchEntry(r))
		if len(batch) >= batchSize {
			if err := flush(); err != nil {
				return report, err
			}
		}
	}
	if err := flush(); err != nil {
		return report, err
	}
	return report, nil
}

// batchEntry translates a resultItem into the store-level batch op shape.
// Unchanged rows become TouchSeen with LastSeenRunID pinned to the current
// run; added, modified and retimed rows become Upsert. The store-side helpers read the
// fields each op needs and ignore the rest.
func (i *indexer) batchEntry(r resultItem) store.IndexBatchEntry {
	if r.kind == kindUnchanged {
		row := r.row
		row.LastSeenRunID = i.runID
		return store.IndexBatchEntry{Kind: store.BatchOpTouchSeen, Row: row}
	}
	return store.IndexBatchEntry{Kind: store.BatchOpUpsert, Row: r.row}
}

func tally(report *Report, kind changeKind) {
	switch kind {
	case kindAdded:
		report.Added++
	case kindModified:
		report.Modified++
	case kindUnchanged, kindRetimed:
		report.Unchanged++
	}
}

func (i *indexer) waitForWalker() error {
	err := <-i.walkErrCh
	if err == nil {
		return nil
	}
	// Treat context cancellation as a fatal failure rather than silently
	// declaring success: if the walk was cut short, we have not seen every
	// file, and running MarkMissing afterwards would flip live rows to
	// missing. The deferred finishRun in Index() classifies this as
	// RunStatusFailed via the propagated error.
	return fmt.Errorf("walk: %w", err)
}

// vanished reports whether r failed because its path is gone. A path which its
// folder still lists is there, although some network shares answer "no such
// file" when it is opened.
func (i *indexer) vanished(r resultItem) bool {
	if !errors.Is(r.err, fs.ErrNotExist) {
		return false
	}
	dir, name := filepath.Split(filepath.Join(i.absRoot, filepath.FromSlash(r.path)))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == name })
}

// finalizeMissing flips DB rows in this volume that we did not encounter to
// status='missing' (or counts what would be flipped, in DryRun mode). It is
// only safe to call after a fully clean walk: a partial walk (per-file
// errors) leaves some files un-touched even though they exist on disk, so
// MarkMissing is skipped and report.Missing stays at zero in that case.
//
// A brand-new dry-run volume (volumeExists=false) has no rows to flip. A restore
// which is unfinished as the walk begins or ends may still bring back what the
// walk didn't find, so those rows stay as they are.
func (i *indexer) finalizeMissing(report *Report) error {
	atEnd, err := volmark.UnfinishedRestore(i.absRoot)
	if err != nil {
		return err
	}
	report.UnfinishedRestore = cmp.Or(i.unfinishedRestore, atEnd)
	if !i.volumeExists || report.Errors > 0 || report.UnfinishedRestore != "" {
		return nil
	}
	if !i.opts.DryRun {
		return i.markGone(report)
	}
	present, err := i.store.ListPresentPathsUnder(i.ctx, i.volumeID)
	if err != nil {
		return fmt.Errorf("list present: %w", err)
	}
	for p := range present {
		if _, ok := i.seen[p]; !ok && !i.ignores(p) {
			report.Missing++
		}
	}
	return nil
}

// markGone marks the files which the walk did not find. In a folder which other
// machines sync to, a vanished file can count as lost (store.MarkLost).
func (i *indexer) markGone(report *Report) error {
	lose, err := i.store.ReceivesSyncs(i.ctx, i.volumeID)
	if err != nil {
		return err
	}
	var n int64
	if lose {
		n, report.Lost, err = i.store.MarkLost(i.ctx, i.volumeID, i.runID)
	} else {
		n, err = i.store.MarkMissing(i.ctx, i.volumeID, i.runID)
	}
	if err != nil {
		return fmt.Errorf("mark missing: %w", err)
	}
	report.Missing = int(n)
	return nil
}

// process is the per-file decision: shallow shortcut, hash, classify as
// added/modified/unchanged. buf is the worker-local scratch buffer threaded
// through to hashFile so the 1 MiB io.CopyBuffer allocation happens once
// per worker, not once per file.
func (i *indexer) process(w workItem, buf []byte) resultItem {
	var existing store.FileRow
	var hasExisting bool
	if i.preloaded != nil {
		// Workers read the preloaded map concurrently; map reads are safe
		// because the map is never written after newIndexer populated it.
		if row, ok := i.preloaded[w.relPath]; ok {
			existing, hasExisting = row, true
		}
	}

	if i.opts.Shallow && hasExisting && metadataMatches(existing, w) {
		return resultItem{row: existing, kind: kindUnchanged}
	}

	hashed, err := hashFile(w.absPath, buf)
	if err != nil {
		return resultItem{path: w.relPath, err: fmt.Errorf("hash %s: %w", w.absPath, err)}
	}

	row := i.rowFor(w, hashed)
	if !hasExisting {
		return resultItem{row: row, kind: kindAdded}
	}
	if bytes.Equal(existing.Blake3, hashed.digest) && existing.Status == store.StatusPresent {
		if w.mtimeNs != existing.MtimeNs {
			return resultItem{row: row, kind: kindRetimed}
		}
		return resultItem{row: existing, kind: kindUnchanged}
	}
	return resultItem{row: row, kind: kindModified}
}

// metadataMatches reports whether the on-disk size and mtime agree with the
// stored row's metadata and the row is currently 'present'. This is the
// signal --shallow uses to skip re-hashing.
func metadataMatches(existing store.FileRow, w workItem) bool {
	return existing.Status == store.StatusPresent &&
		existing.SizeBytes == w.sizeBytes &&
		existing.MtimeNs == w.mtimeNs
}

// rowFor builds the file row. The size is the one read after hashing, so that
// it matches the digest and the immutable contents row. The time is the walk's:
// a write during the hash then leaves it behind the disk's, and a shallow index
// reads the file again.
func (i *indexer) rowFor(w workItem, hashed hashedFile) store.FileRow {
	return store.FileRow{
		VolumeID:       i.volumeID,
		Path:           w.relPath,
		Blake3:         hashed.digest,
		SizeBytes:      hashed.sizeBytes,
		MtimeNs:        w.mtimeNs,
		Status:         store.StatusPresent,
		FirstSeenRunID: i.runID,
		LastSeenRunID:  i.runID,
		IndexedAtNs:    store.NowNs(),
	}
}

// refuseStrangeFolder refuses a folder of an indexed volume that has no marker
// and holds none of its files, such as one on a new or unmounted disk, before
// indexing it records every one of them as missing.
func refuseStrangeFolder(ctx context.Context, s *store.Store, volumeID int64, absRoot, volumeName string) error {
	if _, err := volmark.Read(absRoot); !errors.Is(err, volmark.ErrMissing) {
		return nil
	}
	if _, err := s.LatestSuccessfulIndexRun(ctx, volumeID); store.IsNotFound(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("look up the last index run: %w", err)
	}
	present, err := s.ListPresentPathsUnder(ctx, volumeID)
	if err != nil {
		return fmt.Errorf("list indexed files: %w", err)
	}
	for rel := range present {
		if _, err := os.Lstat(filepath.Join(absRoot, filepath.FromSlash(rel))); err == nil {
			return nil
		}
	}
	if len(present) == 0 {
		return nil
	}
	return fmt.Errorf("volume %q at %s has no %s marker and holds none of the %d file(s) indexed for it. "+
		"If it lies on a disk of its own, mount that disk first. "+
		"Otherwise bring the files back with `squirrel restore %s`, or, if the index came from another destination, with `squirrel restore --whole-computer --from <destination>`, naming this volume's own destination (move anything the folder holds elsewhere first). "+
		"If you deleted them on purpose, restore, then delete the files again and keep %s; "+
		"on a machine that others sync to, delete them with `squirrel delete`",
		volumeName, absRoot, volmark.MarkerName, len(present), volumeName, volmark.MarkerName)
}

// ensureMarker checks the marker which identifies the folder as the volume
// opts.Name, and writes it on first contact. It works inside the run, so that a
// folder whose marker can't be read or written leaves a failed run. A dry run,
// which writes nothing, and a volume without a name have no marker to check.
func (i *indexer) ensureMarker() error {
	if i.opts.DryRun || i.opts.Name == "" {
		return nil
	}
	self, err := i.store.GetSelfNode(i.ctx)
	if err != nil {
		return fmt.Errorf("resolve self node for marker: %w", err)
	}
	return i.ensureVolumeMarker(self.Name)
}

// ensureVolumeMarker reads the .squirrel-volume marker of the folder and
// writes a fresh one when missing. A mismatch (the marker names a
// different volume) is refused so a typo'd vol.Path can't silently
// repurpose another squirrel volume's tree as a new one. The write
// path stamps node attribution for forensic value; subsequent runs
// leave the existing marker untouched.
//
// The fresh one names no offload, so an index which went back would count as
// current. It forgets first, as before an offload which it doesn't know. A machine
// that others sync to forgets nothing: it proposes no missing file for deletion, and
// the others hear from its index what was deleted.
func (i *indexer) ensureVolumeMarker(nodeName string) error {
	err := volmark.Validate(i.absRoot, i.opts.Name)
	if !errors.Is(err, volmark.ErrMissing) {
		return err
	}
	receives, err := i.store.ReceivesSyncs(i.ctx, i.volumeID)
	if err != nil {
		return err
	}
	if !receives {
		if err := i.store.ForgetSharedState(i.ctx, i.volumeID); err != nil {
			return err
		}
	}
	return volmark.Write(i.absRoot, volmark.Marker{
		Volume:    i.opts.Name,
		Node:      nodeName,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

// resolveVolume returns the volume for absRoot and whether it already exists
// in the database. When name is non-empty, the lookup is by name first;
// otherwise the legacy path-keyed behaviour applies. In dry-run mode against
// a never-indexed path the returned Volume has no row backing it
// (exists=false); callers must avoid issuing volume-scoped DB queries
// against it.
func resolveVolume(ctx context.Context, s *store.Store, name, absRoot string, dryRun bool) (store.Volume, bool, error) {
	if name != "" {
		return resolveNamedVolume(ctx, s, name, absRoot, dryRun)
	}
	if !dryRun {
		v, err := s.GetOrCreateVolume(ctx, absRoot)
		if err != nil {
			return store.Volume{}, false, fmt.Errorf("resolve volume: %w", err)
		}
		return v, true, nil
	}
	v, err := s.GetVolumeByPath(ctx, absRoot)
	if err == nil {
		return v, true, nil
	}
	if !store.IsNotFound(err) {
		return store.Volume{}, false, fmt.Errorf("lookup volume: %w", err)
	}
	return store.Volume{Path: absRoot}, false, nil
}

// resolveNamedVolume is the config-aware path: the caller passes a volume
// name (from config) plus the absolute path declared for that name. If a
// volume row already exists under this name, its path must match — a
// mismatch indicates the config moved the volume to a new location, which
// the user must resolve explicitly (re-name in config or migrate the DB).
func resolveNamedVolume(ctx context.Context, s *store.Store, name, absRoot string, dryRun bool) (store.Volume, bool, error) {
	v, err := s.GetVolumeByName(ctx, name)
	if err == nil {
		if v.Path != absRoot {
			return store.Volume{}, false, volmark.MovedError(name, v.Path, absRoot)
		}
		return v, true, nil
	}
	if !store.IsNotFound(err) {
		return store.Volume{}, false, fmt.Errorf("lookup volume by name: %w", err)
	}
	if dryRun {
		return store.Volume{Name: name, Path: absRoot}, false, nil
	}
	created, err := s.CreateVolume(ctx, name, absRoot)
	if err != nil {
		return store.Volume{}, false, fmt.Errorf("create volume %q: %w", name, err)
	}
	return created, true, nil
}

// hashReadBufferSize is the read buffer io.CopyBuffer hands to the file →
// BLAKE3 copy. io.Copy's default 32 KiB triggers ~80 read syscalls on the
// 2.5 MB average file in this volume; at 1 MiB it's 3. Bigger reads also
// let APFS readahead engage, since the kernel grows its readahead window
// based on observed read sizes. The buffer is allocated once per worker
// (see (*indexer).worker) and threaded through to amortise the cost across
// the run; allocating per-file made GC pressure outweigh the syscall win.
const hashReadBufferSize = 1 << 20

// hashedFile is the digest of a file's bytes paired with the size read from the
// same open handle immediately after hashing.
type hashedFile struct {
	digest    []byte
	sizeBytes int64
}

// hashFile hashes the file at path and reads its size from the open handle
// after the hash completes. Stat-after-hash on the live handle (rather than
// re-opening by path, which would reintroduce a race) pins the size to the same
// bytes that produced the digest, even if the file was growing during the
// walk-to-hash window.
//
// Residual: an append landing between the hash reaching EOF and the Stat
// can still report a size above the bytes hashed; the window is a single
// syscall gap (vs. the whole walk-to-hash span this closes), and a later
// re-index of the settled file supersedes to a consistent row.
func hashFile(path string, buf []byte) (hashedFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return hashedFile{}, err
	}
	defer f.Close()
	h := blake3.New()
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return hashedFile{}, err
	}
	fi, err := f.Stat()
	if err != nil {
		return hashedFile{}, err
	}
	return hashedFile{
		digest:    h.Sum(nil),
		sizeBytes: fi.Size(),
	}, nil
}
