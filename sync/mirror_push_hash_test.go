package sync

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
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

// TestSFTPMirrorPushHashesABatchInOneCommand: one command answers for a batch.
// Only a staged file it gives no answer for is asked about alone, and one it
// gives another digest for is read back.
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
			single: func(n int64, _ int) bool { return n == 0 }},
		"a sha256sum that computes another hash": {commands: map[string]string{"sha256sum": "blake3", "xargs": "xargs"},
			together: 2, proven: true,
			single: func(n int64, _ int) bool { return n == 0 }},
		"no commands": {commands: serverNoCommand, together: 2,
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
			if c.proven {
				f.checkAlgo(t, store.ChecksumAlgoSHA256)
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

// damagedStaging is a server on which the staged file of one path changes
// before the batch command reads it.
type damagedStaging struct {
	transport
	root, key string
}

func (d damagedStaging) HashFiles(ctx context.Context, names []string, size int64) (map[string]string, error) {
	for _, name := range names {
		if !strings.HasSuffix(name, d.key) {
			continue
		}
		staged := filepath.Join(d.root, filepath.FromSlash(name))
		body, err := os.ReadFile(staged)
		if err != nil {
			return nil, err
		}
		body[0] ^= 0xff
		if err := os.WriteFile(staged, body, 0o644); err != nil {
			return nil, err
		}
	}
	return d.transport.HashFiles(ctx, names, size)
}

// moveRoot renames the destination's root and points the destination at it
// there.
func (f *mirrorFixture) moveRoot(t *testing.T, name string) {
	t.Helper()
	to := filepath.Join(filepath.Dir(f.dst), name)
	if err := os.Rename(f.dst, to); err != nil {
		t.Fatal(err)
	}
	f.dst, f.pair.Destination.Root = to, to
}

// TestSFTPMirrorPushDamagedStagedFileReplacesNothing: a staged file damaged on
// the server fails its path before the version there moves, also under a root
// no command line may carry.
func TestSFTPMirrorPushDamagedStagedFileReplacesNothing(t *testing.T) {
	for name, root := range map[string]string{"a plain root": "plain", "a root the command line may not carry": "My Backup é"} {
		t.Run(name, func(t *testing.T) {
			f, _ := serverMirror(t, hashingServer)
			f.moveRoot(t, root)
			f.pushFiles(t, map[string]string{"a.txt": "v1", "b.txt": "w1"})
			f.write(t, "a.txt", "v2")
			f.write(t, "b.txt", "w2")
			f.index(t)

			rep, err := f.pushVia(t, Options{}, func(tr transport) transport {
				return damagedStaging{transport: tr, root: f.dst, key: stagingKey("a.txt")}
			})

			if err == nil || rep.Status != store.RunStatusFailed || len(rep.Transfer.FailedFiles) != 1 ||
				!strings.Contains(rep.Transfer.FailedFiles[0].Message, errReadBackMismatch.Error()) {
				t.Fatalf("push: status=%q err=%v failed=%v, want a.txt alone to fail", rep.Status, err, rep.Transfer.FailedFiles)
			}
			if a, b := f.readDest(t, "a.txt"), f.readDest(t, "b.txt"); a != "v1" || b != "w2" {
				t.Fatalf("destination holds a=%q b=%q, want v1 left in place and w2", a, b)
			}
			if states := f.rowsAt(t, "a.txt"); !slices.Equal(states, []string{store.RemotePathLive}) {
				t.Fatalf("rows of a.txt = %v, want the one live v1", states)
			}
		})
	}
}

// unansweredOnce leaves the first file of every batch out of the answers.
type unansweredOnce struct{ transport }

func (u unansweredOnce) HashFiles(ctx context.Context, names []string, size int64) (map[string]string, error) {
	sums, err := u.transport.HashFiles(ctx, names, size)
	delete(sums, names[0])
	return sums, err
}

// TestSFTPMirrorPushGoesOnHashingAfterARefusedName: a file the batch command
// gives no answer for, under a root no command line may carry, stays without a
// fingerprint, and every other file of this and later batches gets one.
func TestSFTPMirrorPushGoesOnHashingAfterARefusedName(t *testing.T) {
	f, _ := serverMirror(t, hashingServer)
	f.moveRoot(t, "My Backup é")
	files := f.twoBatches(t)
	calls := hashCalls{together: new(atomic.Int64), single: new(atomic.Int64)}

	rep, err := f.pushVia(t, Options{}, func(tr transport) transport {
		calls.transport = unansweredOnce{tr}
		return calls
	})

	if err != nil || rep.Fingerprints != int64(files-2) || len(rep.Warnings) != 1 {
		t.Fatalf("push: err=%v fingerprints=%d warnings=%v, want all but one per batch", err, rep.Fingerprints, rep.Warnings)
	}
	if together, single := calls.together.Load(), calls.single.Load(); together != 2 || single != 2 {
		t.Errorf("asked %d times for a batch and %d for a file, want 2 and 2", together, single)
	}
}
