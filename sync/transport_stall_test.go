package sync

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// hangingReads is a transport whose files read their first bytes, then
// hang until release is closed.
type hangingReads struct {
	transport
	release chan struct{}
}

func (h hangingReads) Get(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader("first"), blockUntil(h.release))), nil
}

type blockUntil chan struct{}

func (b blockUntil) Read([]byte) (int, error) {
	<-b
	return 0, io.EOF
}

// TestStallBoundsEveryRead: a file whose reads stop making progress fails
// with errTransportStalled once the allowance runs out, keeps failing,
// and counts as a call given up on until the read finally returns.
func TestStallBoundsEveryRead(t *testing.T) {
	release := make(chan struct{})
	stalled := new(atomic.Int64)
	s := stallTransport{transport: hangingReads{release: release}, timeout: 50 * time.Millisecond, stalled: stalled}
	rc, err := s.Get(context.Background(), "f")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	buf := make([]byte, 16)
	if n, err := rc.Read(buf); err != nil || string(buf[:n]) != "first" {
		t.Fatalf("first Read = %q, %v; want the bytes that were there", buf[:n], err)
	}
	if _, err := rc.Read(buf); !errors.Is(err, errTransportStalled) {
		t.Fatalf("hanging Read = %v, want errTransportStalled", err)
	}
	if _, err := rc.Read(buf); !errors.Is(err, errTransportStalled) {
		t.Fatalf("Read after a stall = %v, want the stall again", err)
	}
	if stalled.Load() != 1 {
		t.Fatalf("calls given up on = %d, want 1", stalled.Load())
	}
	_ = rc.Close()
	close(release)
	for deadline := time.Now().Add(5 * time.Second); stalled.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if stalled.Load() != 0 {
		t.Fatal("the read that finally returned is still counted as outstanding")
	}
}

// trickle yields one byte after each pause until left runs out.
type trickle struct {
	pause time.Duration
	left  int
}

func (r *trickle) Read(b []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.pause)
	r.left--
	b[0] = 'x'
	return 1, nil
}

type drainingPuts struct{ transport }

func (drainingPuts) Put(_ context.Context, _ string, r io.Reader, _ time.Time) error {
	_, err := io.Copy(io.Discard, r)
	return err
}

// TestStallSparesAnAdvancingTransfer: a Put that keeps reading runs for
// longer than the allowance, because each chunk starts the allowance anew.
func TestStallSparesAnAdvancingTransfer(t *testing.T) {
	const timeout, pause, chunks = 500 * time.Millisecond, 20 * time.Millisecond, 60
	stalled := new(atomic.Int64)
	s := stallTransport{transport: drainingPuts{}, timeout: timeout, stalled: stalled}

	start := time.Now()
	if err := s.Put(context.Background(), "f", &trickle{pause: pause, left: chunks}, time.Time{}); err != nil {
		t.Fatalf("Put = %v, want the advancing transfer spared", err)
	}
	if elapsed := time.Since(start); elapsed < 2*timeout {
		t.Fatalf("Put took %s, want it to outlast two allowances of %s", elapsed, timeout)
	}
	if stalled.Load() != 0 {
		t.Fatalf("calls given up on = %d, want 0", stalled.Load())
	}
}
