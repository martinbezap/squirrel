package sync

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"path"
	"regexp"
	"strings"

	"github.com/zeebo/blake3"
	"golang.org/x/crypto/ssh"
)

// errNoServerHash marks a destination that offers squirrel no hash of its
// own for a file: a local disk, whose bytes squirrel reads back instead, an
// sftp server that runs no hash command, or a name the command line may
// not carry.
var errNoServerHash = errors.New("the destination offers no hash of its own")

// errNameNotCarried is errNoServerHash for one name, which the command line
// may not carry. The server may well hash other files.
var errNameNotCarried = fmt.Errorf("%w for this name", errNoServerHash)

// serverHashCommands are the commands an sftp server runs for each
// hash_algo squirrel's own transport supports.
var serverHashCommands = map[string]string{
	"md5":    "md5sum",
	"sha1":   "sha1sum",
	"sha256": "sha256sum",
	"blake3": "b3sum",
}

// newArtifactHash is the hash algo names, computed on this machine: what
// the server's command must agree with.
func newArtifactHash(algo string) hash.Hash {
	switch algo {
	case "md5":
		return md5.New()
	case "sha1":
		return sha1.New()
	case "sha256":
		return sha256.New()
	case "blake3":
		return blake3.New()
	}
	return nil
}

// commandSafe matches what a server command line may carry unquoted.
var commandSafe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// serverHashProbe is the input the probe hashes on the server.
const serverHashProbe = "squirrel server hash probe\n"

// maxHashOutput bounds what squirrel reads from one hash command.
const maxHashOutput = 4 << 10

// ServerHash runs the destination's hash command on the server over the file
// at name. The command line is built from the destination root and name
// alone, and only when both hold nothing but letters, digits, '.', '_', '-'
// and '/' and name ends in a lowercase hex artifact name — never from a
// mirror path, which is a user's file name. The command is probed once per
// session, by hashing a known input; a server without it gets
// errNoServerHash, and a refused name errNameNotCarried.
func (t *sftpTransport) ServerHash(ctx context.Context, name string) (remoteChecksum, error) {
	if err := t.checkName(name); err != nil {
		return remoteChecksum{}, err
	}
	if err := requireKind(name, kindFile, t.lstat); err != nil {
		return remoteChecksum{}, err
	}
	target, err := t.hashTarget(name)
	if err != nil {
		return remoteChecksum{}, err
	}
	if err := t.probeServerHash(ctx); err != nil {
		return remoteChecksum{}, err
	}
	out, err := t.runCommand(ctx, serverHashCommands[t.hashAlgo]+" "+target, nil, maxHashOutput)
	if err != nil {
		return remoteChecksum{}, err
	}
	sum, err := parseHashOutput(out, newArtifactHash(t.hashAlgo).Size())
	if err != nil {
		return remoteChecksum{}, fmt.Errorf("hash %s on the server: %w", name, err)
	}
	return remoteChecksum{Algo: t.hashAlgo, Value: sum}, nil
}

// hashTarget is the command-line argument naming name on the server, or
// errNameNotCarried when the command line may not carry it.
func (t *sftpTransport) hashTarget(name string) (string, error) {
	if _, ok := serverHashCommands[t.hashAlgo]; !ok {
		return "", fmt.Errorf("%w: no hash_algo names a command squirrel runs", errNoServerHash)
	}
	full := path.Join(t.root, name)
	if !commandSafe.MatchString(full) || !isStagingKey(path.Base(name)) {
		return "", fmt.Errorf("%w: %s holds characters squirrel never puts on a server command line", errNameNotCarried, full)
	}
	return t.commandPath(name), nil
}

// probeServerHash asks the server to hash a known input, and remembers
// whether its command agreed with this machine once the server has
// answered: a session that could not even start the command is asked
// again next time.
func (t *sftpTransport) probeServerHash(ctx context.Context) error {
	t.probeMu.Lock()
	defer t.probeMu.Unlock()
	if !t.probed {
		t.probed, t.probeErr = t.runProbe(ctx)
	}
	return t.probeErr
}

func (t *sftpTransport) runProbe(ctx context.Context) (bool, error) {
	h := newArtifactHash(t.hashAlgo)
	h.Write([]byte(serverHashProbe))
	command := serverHashCommands[t.hashAlgo]
	out, err := t.runCommand(ctx, command, strings.NewReader(serverHashProbe), maxHashOutput)
	if err != nil {
		_, answered := errors.AsType[*ssh.ExitError](err)
		return answered, fmt.Errorf("%w: %w", errNoServerHash, err)
	}
	sum, err := parseHashOutput(out, h.Size())
	if err != nil || sum != hex.EncodeToString(h.Sum(nil)) {
		return true, fmt.Errorf("%w: %s on the server does not compute %s", errNoServerHash, command, t.hashAlgo)
	}
	return true, nil
}

// hashFilesCommand hashes the files whose NUL-terminated names arrive on its
// input. The command line is fixed, so no shell ever reads a file name.
const hashFilesCommand = "xargs -0 sha256sum"

// escapedInSums are the characters sha256sum, in some versions, writes escaped
// in a name. A name holding one is never sent, so that every answer line names
// its file as it is and no name can pass for another file's answer.
const escapedInSums = "\\\n\r"

// noiseAllowance is what a command may print beside the answers, a login
// shell's greeting among it, before answers are cut off.
const noiseAllowance = 64 << 10

// HashFiles runs hashFilesCommand over names. Whatever the command does — fail,
// stop halfway, print something else — only the complete answer lines it
// printed count.
func (t *sftpTransport) HashFiles(ctx context.Context, names []string, _ int64) (map[string]string, error) {
	var input strings.Builder
	sent := make(map[string]string, len(names))
	limit := noiseAllowance
	for _, name := range names {
		full := t.commandPath(name)
		if !validName(name) || strings.ContainsAny(full, escapedInSums+"\x00") {
			continue
		}
		sent[full] = name
		input.WriteString(full + "\x00")
		limit += hex.EncodedLen(sha256.Size) + len("  \n") + len(full)
	}
	if len(sent) == 0 {
		return nil, nil
	}
	out, _ := t.runCommand(ctx, hashFilesCommand, strings.NewReader(input.String()), limit)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return parseSumLines(out, sent), nil
}

// parseSumLines reads sha256sum's answers about the files in sent, which maps
// each name as it went to the server to the name it was asked under. A line
// counts when it ends in a line break and holds a digest, the separator and a
// sent name, and nothing else. A name answered with two digests has none.
func parseSumLines(out string, sent map[string]string) map[string]string {
	const digest = 2 * sha256.Size
	answers, disputed := map[string]string{}, map[string]bool{}
	for line := range strings.SplitAfterSeq(out, "\n") {
		line, complete := strings.CutSuffix(line, "\n")
		if !complete || len(line) < digest+2 {
			continue
		}
		if _, err := hex.DecodeString(line[:digest]); err != nil {
			continue
		}
		if sep := line[digest : digest+2]; sep != "  " && sep != " *" {
			continue
		}
		name, ok := sent[line[digest+2:]]
		if !ok {
			continue
		}
		sum := strings.ToLower(line[:digest])
		if before, seen := answers[name]; seen && before != sum {
			disputed[name] = true
		}
		answers[name] = sum
	}
	for name := range disputed {
		delete(answers, name)
	}
	return answers
}

// commandPath is name as a command on the server takes it: below the root, and
// starting with "./" under a relative one, so it never reads as an option.
func (t *sftpTransport) commandPath(name string) string {
	full := path.Join(t.root, name)
	if !strings.HasPrefix(full, "/") {
		full = "./" + full
	}
	return full
}

// runCommand runs cmd in a session of its own and returns the first limit
// bytes it printed, also when it failed. It returns as soon as ctx ends.
func (t *sftpTransport) runCommand(ctx context.Context, cmd string, stdin io.Reader, limit int) (string, error) {
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := t.runSession(ctx, cmd, stdin, limit)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		return r.out, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// runSession is runCommand's session, closed when ctx ends.
func (t *sftpTransport) runSession(ctx context.Context, cmd string, stdin io.Reader, limit int) (string, error) {
	s, err := t.conn.NewSession()
	if err != nil {
		return "", fmt.Errorf("open a session for %s: %w", cmd, err)
	}
	defer func() { _ = s.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	var out bytes.Buffer
	s.Stdin = stdin
	s.Stdout = &limitedWriter{w: &out, n: limit}
	err = s.Run(cmd)
	if err != nil {
		err = fmt.Errorf("run %s on the server: %w", cmd, err)
	}
	return out.String(), err
}

// parseHashOutput reads the digest a sum command printed first: size bytes
// of lowercase hex.
func parseHashOutput(out string, size int) (string, error) {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", errors.New("the command printed nothing")
	}
	sum := strings.ToLower(fields[0])
	if b, err := hex.DecodeString(sum); err != nil || len(b) != size {
		return "", fmt.Errorf("the command printed %q, not a digest", fields[0])
	}
	return sum, nil
}

// limitedWriter keeps the first n bytes written to it and drops the rest.
type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	keep := min(len(p), l.n)
	if keep > 0 {
		if _, err := l.w.Write(p[:keep]); err != nil {
			return 0, err
		}
		l.n -= keep
	}
	return len(p), nil
}
