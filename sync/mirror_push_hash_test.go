package sync

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
)

// hashCalls counts the hash commands a push asks for, and holds back the
// answers of those that are silent until the push gives up on them.
type hashCalls struct {
	transport
	together, single             *atomic.Int64
	silentTogether, silentSingle bool
}

func (h hashCalls) HashFiles(ctx context.Context, names []string, size int64) (map[string]string, error) {
	h.together.Add(1)
	if h.silentTogether {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.transport.HashFiles(ctx, names, size)
}

func (h hashCalls) ServerHash(ctx context.Context, name string) (remoteChecksum, error) {
	h.single.Add(1)
	if h.silentSingle {
		<-ctx.Done()
		return remoteChecksum{}, ctx.Err()
	}
	return h.transport.ServerHash(ctx, name)
}

// twoBatches writes and indexes more files than one batch of a push holds.
func (f *mirrorFixture) twoBatches(t *testing.T) int {
	t.Helper()
	const files = 70
	for i := range files {
		f.write(t, fmt.Sprintf("%02d.txt", i), fmt.Sprintf("content %d", i))
	}
	f.index(t)
	return files
}

// TestSFTPMirrorPushHashesABatchInOneCommand: one command answers for a batch,
// and only a staged file it gives no matching digest for is asked about alone.
func TestSFTPMirrorPushHashesABatchInOneCommand(t *testing.T) {
	cases := map[string]struct {
		commands map[string]string
		answers  func(names []string, out io.Writer) uint32
		together int64
		single   func(n int64, files int) bool
		proven   bool
	}{
		"xargs": {commands: hashingServer, together: 2, proven: true,
			single: func(n int64, _ int) bool { return n == 0 }},
		"no xargs": {commands: serverNoXargs, together: 2, proven: true,
			single: func(n int64, files int) bool { return n == int64(files) }},
		"another digest from the batch command": {commands: hashingServer, together: 2, proven: true,
			answers: func(names []string, out io.Writer) uint32 {
				for _, name := range names {
					_, _ = fmt.Fprintf(out, "%064d  %s\n", 0, name)
				}
				return 0
			},
			single: func(n int64, files int) bool { return n == int64(files) }},
		"another hash": {commands: map[string]string{"sha256sum": "blake3", "xargs": "xargs"}, together: 1,
			single: func(n int64, _ int) bool { return n <= maxServerHashes }},
		"no commands": {commands: serverNoCommand, together: 1,
			single: func(n int64, _ int) bool { return n <= maxServerHashes }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, srv := serverMirror(t, c.commands)
			if c.answers != nil {
				srv.answersXargsWith(c.answers)
			}
			files := f.twoBatches(t)
			calls := hashCalls{together: new(atomic.Int64), single: new(atomic.Int64)}

			rep, err := f.pushVia(t, Options{}, func(tr transport) transport {
				calls.transport = tr
				return calls
			})

			if err != nil {
				t.Fatalf("push: %v, warnings %v", err, rep.Warnings)
			}
			if got := calls.together.Load(); got != c.together {
				t.Errorf("batch commands = %d, want %d", got, c.together)
			}
			if got := calls.single.Load(); !c.single(got, files) {
				t.Errorf("single hashes = %d", got)
			}
			if proven := rep.Fingerprints == int64(files) && len(rep.Warnings) == 0; proven != c.proven {
				t.Errorf("fingerprints = %d, warnings = %v", rep.Fingerprints, rep.Warnings)
			}
		})
	}
}

// TestSFTPMirrorPushGivesUpOnASilentHashCommand: a command that answers nothing
// for the stall limit leaves the files without a fingerprint, and the push asks
// for no further hash.
func TestSFTPMirrorPushGivesUpOnASilentHashCommand(t *testing.T) {
	cases := map[string]struct {
		commands map[string]string
		calls    hashCalls
	}{
		"the batch command":    {commands: hashingServer, calls: hashCalls{silentTogether: true}},
		"the command per file": {commands: serverNoXargs, calls: hashCalls{silentSingle: true}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := serverMirror(t, c.commands)
			f.twoBatches(t)
			calls := c.calls
			calls.together, calls.single = new(atomic.Int64), new(atomic.Int64)
			h := f.handler(t)
			h.stallTimeout = time.Second
			h.openTransport = func(ctx context.Context, d *config.Destination) (transport, error) {
				raw, err := openDestinationTransport(ctx, d)
				calls.transport = raw
				return calls, err
			}

			rep, err := h.Push(context.Background(), Options{})

			if err != nil || rep.Fingerprints != 0 || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "made no progress") {
				t.Fatalf("push: err=%v fingerprints=%d warnings=%v, want a warning alone", err, rep.Fingerprints, rep.Warnings)
			}
			if together, single := calls.together.Load(), calls.single.Load(); together != 1 || single > maxServerHashes {
				t.Errorf("asked %d times for a batch and %d for a file, want one stall", together, single)
			}
		})
	}
}
