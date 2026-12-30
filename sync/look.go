package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// DestinationLook returns how offload looks at dest right before it deletes
// files of the folder at source, as an offload.Look. It opens the root anew for
// each question, for reading alone, and looks at what each record names until
// one of a file's records holds. A record that holds inside source on a local
// disk fails the look with store.ErrInsideSource. It returns as soon as its
// context is cancelled, also while a call hangs.
func DestinationLook(dest *config.Destination, source string) func(context.Context, string, [][]store.Proof) ([]error, error) {
	return destinationLook{dest: dest, source: source, open: openReadOnly, timeout: DefaultStallTimeout}.look
}

type destinationLook struct {
	dest   *config.Destination
	source string
	open   func(context.Context, *config.Destination, ...string) (transport, namer, error)
	// timeout bounds the open and the check of where a file lies; the calls on
	// the open root have their own.
	timeout time.Duration
}

// limit bounds by progress what a look does beside the calls on the open root.
func (l destinationLook) limit() stallTransport {
	return stallTransport{timeout: l.timeout, stalled: stalledCounter(l.dest.Name)}
}

func (l destinationLook) look(ctx context.Context, volume string, files [][]store.Proof) ([]error, error) {
	type answer struct {
		unseen []error
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		unseen, err := l.lookOnRoot(ctx, volume, files)
		done <- answer{unseen, err}
	}()
	select {
	case a := <-done:
		return a.unseen, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l destinationLook) lookOnRoot(ctx context.Context, volume string, files [][]store.Proof) ([]error, error) {
	tr, names, err := l.openRoot(ctx, volume)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tr.Close() }()
	s := &sighting{
		dest: l.dest, source: l.source, tr: tr, names: names, limit: l.limit(),
		marked: map[string]error{}, seen: map[string]error{}, apart: map[string]bool{},
	}
	if err := s.underMarker(ctx, volume); err != nil {
		return nil, err
	}
	unseen := make([]error, len(files))
	for i, records := range files {
		if unseen[i], err = s.anyOf(ctx, records); err != nil {
			return nil, err
		}
	}
	return unseen, nil
}

// openRoot is open bounded by the stall timeout, since a hung disk can hold up
// the open itself.
func (l destinationLook) openRoot(ctx context.Context, volume string) (transport, namer, error) {
	type root struct {
		tr    transport
		names namer
	}
	r, err := bounded(ctx, l.limit(), "open the root", func(ctx context.Context, _ func(time.Duration)) (root, error) {
		tr, names, err := l.open(ctx, l.dest, volume)
		return root{tr, names}, err
	})
	return r.tr, r.names, err
}

// sighting is one look at an open root. Each marker and each file is looked at
// once.
type sighting struct {
	dest   *config.Destination
	source string
	tr     transport
	names  namer
	limit  stallTransport
	marked map[string]error
	seen   map[string]error
	// apart holds the directories on the root that are outside source.
	apart map[string]bool
}

// anyOf is nil when one of the records holds, and else what stands in the way
// of the last one. err ends the look.
func (s *sighting) anyOf(ctx context.Context, records []store.Proof) (unseen, err error) {
	unseen = errors.New("no record of it counts")
	for _, r := range records {
		if unseen, err = s.record(ctx, r); err != nil || unseen == nil {
			return nil, err
		}
	}
	return unseen, nil
}

// record looks at what p names: a mirror copy below the marker of its folder,
// with the recorded size and time, or an object or pack of the recorded size.
func (s *sighting) record(ctx context.Context, p store.Proof) (unseen, err error) {
	if c := p.Copy; c != nil {
		if err := s.underMarker(ctx, c.Volume); err != nil {
			return s.failed(ctx, err)
		}
		return s.stat(ctx, storedCopyName(*c), func(e entry) bool { return matchesRecord(e, c.RemotePath) })
	}
	if !s.dest.Encrypted() {
		return fmt.Errorf("it is recorded as a packed file, which a mirror does not hold: %w", store.ErrNotAsRecorded), nil
	}
	name, size := rootFile(s.names, p.Pack, p.Key, p.Size)
	return s.stat(ctx, name, func(e entry) bool { return e.kind == kindFile && e.size == size })
}

// underMarker fails unless folder's directory holds the marker that names it.
func (s *sighting) underMarker(ctx context.Context, folder string) error {
	err, looked := s.marked[folder]
	if !looked {
		err = requireVolumeMarkers(ctx, s.tr, s.dest, s.names, []string{folder})
		s.marked[folder] = err
	}
	return err
}

func (s *sighting) stat(ctx context.Context, name string, asRecorded func(entry) bool) (unseen, err error) {
	if unseen, looked := s.seen[name]; looked {
		return unseen, nil
	}
	e, err := s.tr.Stat(ctx, name)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errParentNotDir), err == nil && !asRecorded(e):
		unseen = fmt.Errorf("%s: %w", (&destinationRoot{dest: s.dest}).where(name), store.ErrNotAsRecorded)
	case err != nil:
		if unseen, err = s.failed(ctx, err); err != nil {
			return nil, err
		}
	default:
		if err := s.outsideSource(ctx, path.Dir(name)); err != nil {
			return nil, err
		}
	}
	s.seen[name] = unseen
	return unseen, nil
}

// outsideSource fails when the directory dir on a local root is the source
// folder or lies below it, or when that can't be told.
func (s *sighting) outsideSource(ctx context.Context, dir string) error {
	if s.dest.Type != "local" || s.apart[dir] {
		return nil
	}
	_, err := bounded(ctx, s.limit, "find where "+dir+" lies", func(context.Context, func(time.Duration)) (struct{}, error) {
		return struct{}{}, checkOutside(s.source, s.dest.Root, filepath.FromSlash(dir))
	})
	if err != nil {
		return fmt.Errorf("destination %q: %s: %w", s.dest.Name, (&destinationRoot{dest: s.dest}).where(dir), err)
	}
	s.apart[dir] = true
	return nil
}

// checkOutside is requireOutside as a look runs it.
var checkOutside = requireOutside

// requireOutside goes up from dir under root to the top of the filesystem and
// fails on the way at the directory that source is.
func requireOutside(source, root, dir string) error {
	folder, err := os.Stat(source)
	if err != nil {
		return err
	}
	if root, err = physicalPath(root); err != nil {
		return err
	}
	for at := filepath.Join(root, dir); ; at = filepath.Dir(at) {
		info, err := os.Stat(at)
		switch {
		case err != nil:
			return err
		case os.SameFile(folder, info):
			return store.ErrInsideSource
		case filepath.Dir(at) == at:
			return nil
		}
	}
}

// physicalPath is the absolute path of dir with every symlink resolved, the way
// the system follows it.
func physicalPath(dir string) (string, error) {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil || filepath.IsAbs(dir) {
		return dir, err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

// failed is what stands in the way after a call that failed with callErr, or the
// end of the look where the destination stopped answering.
func (s *sighting) failed(ctx context.Context, callErr error) (unseen, err error) {
	if errors.Is(callErr, errTransportStalled) || ctx.Err() != nil {
		return nil, callErr
	}
	return callErr, nil
}
