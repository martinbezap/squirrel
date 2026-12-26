package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// DestinationLook returns how offload looks at dest right before it deletes, as
// an offload.Look. It opens the root anew for each batch, for reading alone, and
// looks at what each record names until one of a file's records holds. It
// returns as soon as its context is cancelled, also while a call hangs.
func DestinationLook(dest *config.Destination) func(context.Context, string, [][]store.Proof) ([]error, error) {
	return destinationLook{dest: dest, open: openReadOnly, timeout: DefaultStallTimeout}.look
}

type destinationLook struct {
	dest *config.Destination
	open func(context.Context, *config.Destination, ...string) (transport, namer, error)
	// timeout bounds the open; the calls on the open root have their own.
	timeout time.Duration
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
	s := &sighting{dest: l.dest, tr: tr, names: names, marked: map[string]error{}, seen: map[string]error{}}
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
	limit := stallTransport{timeout: l.timeout, stalled: stalledCounter(l.dest.Name)}
	r, err := bounded(ctx, limit, "open the root", func(ctx context.Context, _ func(time.Duration)) (root, error) {
		tr, names, err := l.open(ctx, l.dest, volume)
		return root{tr, names}, err
	})
	return r.tr, r.names, err
}

// sighting is one look at an open root. Each marker and each file is looked at
// once.
type sighting struct {
	dest   *config.Destination
	tr     transport
	names  namer
	marked map[string]error
	seen   map[string]error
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
	name, size := rootFile(s.names, s.dest.Encrypted, p.Pack, p.Key, p.Size)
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
	}
	s.seen[name] = unseen
	return unseen, nil
}

// failed is what stands in the way after a call that failed with callErr, or the
// end of the look where the destination stopped answering.
func (s *sighting) failed(ctx context.Context, callErr error) (unseen, err error) {
	if errors.Is(callErr, errTransportStalled) || ctx.Err() != nil {
		return nil, callErr
	}
	return callErr, nil
}
