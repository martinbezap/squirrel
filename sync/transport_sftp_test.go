package sync

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/mbertschler/squirrel/config"
)

// sftpTestServer is an in-process ssh server whose sftp subsystem serves
// the real filesystem, with password "p" for user "u" and one client key
// allowed.
type sftpTestServer struct {
	addr     string
	hostKeys []ssh.Signer
	// clientKey is the private half of the one client key the server
	// accepts.
	clientKey ed25519.PrivateKey
	// hung, once closed, makes the sftp subsystem stop reading requests,
	// as a server whose disk hangs does.
	hung chan struct{}

	mu sync.Mutex
	// conns are the connections accepted so far, and diesIn counts the file
	// hashes left before the server drops them all.
	conns  []net.Conn
	diesIn int
	// commands maps each hash command the server runs to the hash it
	// actually computes; a server with none runs no programs. With "xargs"
	// among them it also runs `xargs -0 sha256sum`.
	commands map[string]string
	// xargs answers `xargs -0 sha256sum` over names in place of the server,
	// and returns the exit status.
	xargs func(names []string, out io.Writer) uint32
	// shell, when set, runs every command as a login shell does, on this
	// machine's programs.
	shell string
	// openSSH, when set, is the sftp-server program that serves the sftp
	// subsystem in place of this process.
	openSSH string
}

// servesSFTPWithOpenSSH hands the sftp subsystem to OpenSSH's sftp-server,
// whose RealPath resolves symlinks, and skips the test where there is none.
func (s *sftpTestServer) servesSFTPWithOpenSSH(t *testing.T) {
	t.Helper()
	for _, p := range []string{"/usr/libexec/sftp-server", "/usr/lib/openssh/sftp-server", "/usr/libexec/openssh/sftp-server", "/usr/lib/ssh/sftp-server"} {
		if _, err := os.Stat(p); err == nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.openSSH = p
			return
		}
	}
	t.Skip("no sftp-server on this machine")
}

func (s *sftpTestServer) serveSubsystem(ch ssh.Channel) {
	s.mu.Lock()
	program := s.openSSH
	s.mu.Unlock()
	if program == "" {
		serveSFTP(ch, s.hung)
		return
	}
	defer func() { _ = ch.Close() }()
	c := exec.Command(program)
	c.Stdin, c.Stdout = ch, ch
	_ = c.Run()
}

// runsHashCommands lets the server run the given sum commands, each
// computing the hash its value names.
func (s *sftpTestServer) runsHashCommands(commands map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = commands
}

// diesOnHash makes the server drop every connection when it is asked to
// hash its nth file from now on.
func (s *sftpTestServer) diesOnHash(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.diesIn = n
}

func (s *sftpTestServer) dies() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.diesIn == 0 {
		return false
	}
	s.diesIn--
	if s.diesIn > 0 {
		return false
	}
	for _, c := range s.conns {
		_ = c.Close()
	}
	return true
}

func (s *sftpTestServer) hashCommand(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	algo, ok := s.commands[name]
	return algo, ok
}

func newKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return priv, s
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, s := newKey(t)
	return s
}

// startSFTPServer serves until the test ends. With no host keys given it
// presents one fresh ed25519 key.
func startSFTPServer(t *testing.T, hostKeys ...ssh.Signer) *sftpTestServer {
	t.Helper()
	if len(hostKeys) == 0 {
		hostKeys = []ssh.Signer{newSigner(t)}
	}
	clientKey, clientSigner := newKey(t)
	srv := &sftpTestServer{hostKeys: hostKeys, clientKey: clientKey, hung: make(chan struct{})}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == "u" && string(pw) == "p" {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	for _, k := range hostKeys {
		cfg.AddHostKey(k)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	srv.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.conns = append(srv.conns, c)
			srv.mu.Unlock()
			go serveSSH(c, cfg, srv)
		}
	}()
	return srv
}

func serveSSH(c net.Conn, cfg *ssh.ServerConfig, srv *sftpTestServer) {
	defer func() { _ = c.Close() }()
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range chReqs {
				switch {
				case r.Type == "subsystem" && len(r.Payload) > 4 && string(r.Payload[4:]) == "sftp":
					_ = r.Reply(true, nil)
					go srv.serveSubsystem(ch)
				case r.Type == "exec" && len(r.Payload) > 4:
					_ = r.Reply(true, nil)
					go srv.serveExec(ch, string(r.Payload[4:]))
				default:
					_ = r.Reply(false, nil)
				}
			}
		}()
	}
}

// serveExec runs a sum command the way coreutils does — over the named
// file, or over stdin when none is named — and exits 127 for a command the
// server does not have.
func (s *sftpTestServer) serveExec(ch ssh.Channel, cmd string) {
	defer func() { _ = ch.Close() }()
	status := uint32(0)
	defer func() { _, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status})) }()
	if shell := s.loginShell(); shell != "" {
		status = runInShell(shell, cmd, ch)
		return
	}
	if cmd == hashFilesCommand {
		status = s.serveXargs(ch)
		return
	}
	fields := strings.Fields(cmd)
	algo, ok := s.hashCommand(fields[0])
	if !ok || len(fields) > 2 {
		status = 127
		return
	}
	var in io.Reader = ch
	name := "-"
	if len(fields) == 2 {
		if s.dies() {
			return
		}
		f, err := os.Open(fields[1])
		if err != nil {
			status = 1
			return
		}
		defer f.Close()
		in, name = f, fields[1]
	}
	h := testHash(algo)
	if _, err := io.Copy(h, in); err != nil {
		status = 1
		return
	}
	_, _ = fmt.Fprintf(ch, "%x  %s\n", h.Sum(nil), name)
}

func (s *sftpTestServer) loginShell() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shell
}

func runInShell(shell, cmd string, ch ssh.Channel) uint32 {
	c := exec.Command(shell, "-c", cmd)
	c.Stdin, c.Stdout = ch, ch
	err := c.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return uint32(exit.ExitCode())
	}
	if err != nil {
		return 127
	}
	return 0
}

// answersXargsWith replaces what `xargs -0 sha256sum` prints.
func (s *sftpTestServer) answersXargsWith(f func(names []string, out io.Writer) uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.xargs = f
}

func (s *sftpTestServer) serveXargs(ch ssh.Channel) uint32 {
	input, err := io.ReadAll(ch)
	if err != nil {
		return 1
	}
	s.mu.Lock()
	answer, _, runs := s.xargs, s.commands["sha256sum"], s.commands["xargs"] != ""
	s.mu.Unlock()
	if !runs {
		return 127
	}
	names := strings.Split(strings.TrimSuffix(string(input), "\x00"), "\x00")
	if answer != nil {
		return answer(names, ch)
	}
	return s.sumFiles(names, ch)
}

// sumFiles prints what sha256sum prints for names, and exits 123 as xargs
// does when it failed for one of them.
func (s *sftpTestServer) sumFiles(names []string, out io.Writer) uint32 {
	algo, _ := s.hashCommand("sha256sum")
	status := uint32(0)
	for _, name := range names {
		body, err := os.ReadFile(name)
		if err != nil {
			status = 123
			continue
		}
		h := testHash(algo)
		h.Write(body)
		_, _ = fmt.Fprintf(out, "%x  %s\n", h.Sum(nil), name)
	}
	return status
}

// testHash is the hash a command of the test server computes.
func testHash(algo string) hash.Hash {
	if algo == "blake3" {
		return blake3.New()
	}
	return sha256.New()
}

func serveSFTP(ch ssh.Channel, hung chan struct{}) {
	defer func() { _ = ch.Close() }()
	s, err := sftp.NewServer(hangingChannel{Channel: ch, hung: hung})
	if err != nil {
		return
	}
	_ = s.Serve()
}

// hangingChannel stops delivering requests, even the end of the session,
// once hung is closed.
type hangingChannel struct {
	ssh.Channel
	hung chan struct{}
}

func (h hangingChannel) Read(p []byte) (int, error) {
	n, err := h.Channel.Read(p)
	select {
	case <-h.hung:
		select {}
	default:
		return n, err
	}
}

// knownHosts writes a known_hosts file pinning keys for the server.
func (s *sftpTestServer) knownHosts(t *testing.T, keys ...ssh.PublicKey) string {
	t.Helper()
	var lines []string
	for _, k := range keys {
		lines = append(lines, knownhosts.Line([]string{knownhosts.Normalize(s.addr)}, k))
	}
	p := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// destination is an sftp destination onto root on the server, logging in
// with password "p" and pinning the server's first host key.
func (s *sftpTestServer) destination(t *testing.T, root string) *config.Destination {
	t.Helper()
	host, port, _ := net.SplitHostPort(s.addr)
	return &config.Destination{Name: "box", Type: "sftp", Root: root, Format: config.FormatMirror, Params: map[string]string{
		"host": host, "port": port, "user": "u", "password": "p",
		"known_hosts_file": s.knownHosts(t, s.hostKeys[0].PublicKey()),
	}}
}

func mustDialSFTP(t *testing.T, dest *config.Destination) *sftpTransport {
	t.Helper()
	tr, err := dialSFTP(context.Background(), dest)
	if err != nil {
		t.Fatalf("dialSFTP: %v", err)
	}
	return tr
}

func plantSymlink(t *testing.T, dir string) func(target, name string) {
	return func(target, name string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
}

func TestSFTPTransportContract(t *testing.T) {
	srv := startSFTPServer(t)
	runTransportContract(t, func(t *testing.T) (transport, func(target, name string)) {
		dir := t.TempDir()
		return mustDialSFTP(t, srv.destination(t, dir)), plantSymlink(t, dir)
	})
}

// TestSFTPServersRenameOverAnExistingName pins why the transport checks a
// rename's target itself: the raw protocol rename of the test server
// replaces an existing name.
func TestSFTPServersRenameOverAnExistingName(t *testing.T) {
	tr := mustDialSFTP(t, startSFTPServer(t).destination(t, t.TempDir()))
	t.Cleanup(func() { _ = tr.Close() })
	mustPut(t, tr, "x", "from")
	mustPut(t, tr, "y", "to")
	if err := tr.client.Rename(tr.full("x"), tr.full("y")); err != nil {
		t.Skipf("this server refuses the replacing rename itself: %v", err)
	}
	if got := mustRead(t, tr, "y"); got != "from" {
		t.Fatalf("y after the raw rename = %q, want from", got)
	}
}

// TestSFTPHungServerReleasesTheTransport: a server that stops answering
// neither wedges Close nor a dial past its deadline, so a push that gave
// up on a stalled call can always end.
func TestSFTPHungServerReleasesTheTransport(t *testing.T) {
	srv := startSFTPServer(t)
	tr := mustDialSFTP(t, srv.destination(t, t.TempDir()))
	close(srv.hung)
	closed := make(chan error, 1)
	go func() { closed <- tr.Close() }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked on a hung server")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := dialSFTP(ctx, srv.destination(t, t.TempDir())); err == nil {
		t.Fatal("dial of a server whose sftp subsystem never answers succeeded")
	}
}

func TestSFTPRefusesUnknownHostKey(t *testing.T) {
	srv := startSFTPServer(t)
	dest := srv.destination(t, t.TempDir())
	dest.Params["known_hosts_file"] = srv.knownHosts(t)
	_, err := dialSFTP(context.Background(), dest)
	if !errors.Is(err, errUnknownHostKey) {
		t.Fatalf("dial with an empty known_hosts = %v, want errUnknownHostKey", err)
	}
	want := knownhosts.Line([]string{knownhosts.Normalize(srv.addr)}, srv.hostKeys[0].PublicKey())
	for _, s := range []string{ssh.FingerprintSHA256(srv.hostKeys[0].PublicKey()), want} {
		if !strings.Contains(err.Error(), s) {
			t.Fatalf("refusal lacks %q:\n%v", s, err)
		}
	}

	dest.Params["known_hosts_file"] = filepath.Join(t.TempDir(), "absent")
	if _, err := dialSFTP(context.Background(), dest); !errors.Is(err, errUnknownHostKey) {
		t.Fatalf("dial with no known_hosts file = %v, want errUnknownHostKey", err)
	}
}

func TestSFTPRefusesChangedHostKey(t *testing.T) {
	srv := startSFTPServer(t)
	dest := srv.destination(t, t.TempDir())
	dest.Params["known_hosts_file"] = srv.knownHosts(t, newSigner(t).PublicKey())
	if _, err := dialSFTP(context.Background(), dest); !errors.Is(err, errHostKeyChanged) {
		t.Fatalf("dial with another pinned key = %v, want errHostKeyChanged", err)
	}
}

// TestSFTPNegotiatesThePinnedHostKeyType: a server offering an ed25519 and
// an RSA key, pinned only by its RSA key, is still accepted — the
// handshake asks for the key type known_hosts holds.
func TestSFTPNegotiatesThePinnedHostKeyType(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSigner, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	srv := startSFTPServer(t, newSigner(t), rsaSigner)
	dest := srv.destination(t, t.TempDir())
	dest.Params["known_hosts_file"] = srv.knownHosts(t, rsaSigner.PublicKey())
	tr := mustDialSFTP(t, dest)
	_ = tr.Close()
}

func TestSFTPAuthenticatesByKeyFile(t *testing.T) {
	srv := startSFTPServer(t)
	dest := srv.destination(t, t.TempDir())
	delete(dest.Params, "password")
	block, err := ssh.MarshalPrivateKey(srv.clientKey, "")
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "id")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	dest.Params["key_file"] = keyFile
	tr := mustDialSFTP(t, dest)
	_ = tr.Close()
}

func TestSFTPAuthenticatesThroughAgent(t *testing.T) {
	srv := startSFTPServer(t)
	dest := srv.destination(t, t.TempDir())
	delete(dest.Params, "password")
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: srv.clientKey}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(shortTempDir(t), "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, c); _ = c.Close() }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)
	tr := mustDialSFTP(t, dest)
	_ = tr.Close()

	t.Setenv("SSH_AUTH_SOCK", "")
	if _, err := dialSFTP(context.Background(), dest); err == nil || !strings.Contains(err.Error(), "SSH_AUTH_SOCK") {
		t.Fatalf("dial with no credentials and no agent = %v, want a refusal naming SSH_AUTH_SOCK", err)
	}
}

// shortTempDir is a temporary directory with a path short enough for a
// unix socket.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
