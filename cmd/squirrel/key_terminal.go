package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
)

const (
	ctrlC = 0x03
	ctrlD = 0x04
)

var errKitCancelled = errors.New("cancelled")

// isTerminal and makeRaw are how the key commands reach a terminal.
var (
	isTerminal = func(stream any) bool {
		f, ok := stream.(*os.File)
		return ok && term.IsTerminal(int(f.Fd()))
	}
	// makeRaw stops a stream that isTerminal accepted from showing and acting on
	// what is typed or pasted, until restore is called.
	makeRaw = func(stream any) (restore func(), err error) {
		fd := int(stream.(*os.File).Fd())
		state, err := term.MakeRaw(fd)
		if err != nil {
			return nil, fmt.Errorf("switch off the terminal's echo: %w", err)
		}
		return func() { _ = term.Restore(fd, state) }, nil
	}
)

// rawWriter writes to a terminal in raw mode, which needs its own carriage
// returns.
type rawWriter struct{ w io.Writer }

func (r rawWriter) Write(p []byte) (int, error) {
	if _, err := r.w.Write(bytes.ReplaceAll(p, []byte("\n"), []byte("\r\n"))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// readTypedKit reads a kit from a raw terminal up to Ctrl-D. Ctrl-C, and a
// terminal that goes away, cancel.
func readTypedKit(in io.Reader) ([]byte, error) {
	var kit []byte
	chunk := make([]byte, 4096)
	for {
		n, err := in.Read(chunk)
		for _, b := range chunk[:n] {
			switch b {
			case ctrlC:
				return nil, errKitCancelled
			case ctrlD:
				return unixLines(kit), nil
			}
			kit = append(kit, b)
		}
		if err != nil {
			return nil, errKitCancelled
		}
	}
}

// readPipedKit reads all of a pipe.
func readPipedKit(in io.Reader) ([]byte, error) {
	kit, err := io.ReadAll(in)
	if err != nil {
		return nil, fmt.Errorf("read the kit: %w", err)
	}
	return unixLines(kit), nil
}

func unixLines(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(b, []byte("\r"), []byte("\n"))
}

// readInterruptibly returns what read does, or errKitCancelled as soon as ctx
// ends, so a command that is told to stop restores its terminal.
func readInterruptibly(ctx context.Context, in io.Reader, read func(io.Reader) ([]byte, error)) ([]byte, error) {
	type result struct {
		kit []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		kit, err := read(in)
		done <- result{kit, err}
	}()
	select {
	case <-ctx.Done():
		return nil, errKitCancelled
	case r := <-done:
		return r.kit, r.err
	}
}
