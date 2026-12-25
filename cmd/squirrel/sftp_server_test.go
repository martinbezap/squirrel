package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// sftpVault is the settings of a vault under root on a loopback server that
// serves this machine's files over sftp and runs sha256sum.
func sftpVault(t *testing.T, root string) string {
	t.Helper()
	return sftpVaultHashingWhile(t, root, func() bool { return true })
}

// sftpVaultWithoutHashCommand is sftpVault on a server that serves files only.
func sftpVaultWithoutHashCommand(t *testing.T, root string) string {
	t.Helper()
	return sftpVaultHashingWhile(t, root, func() bool { return false })
}

// sftpVaultHashingWhile is sftpVault on a server that runs sha256sum only
// while hashes reports true.
func sftpVaultHashingWhile(t *testing.T, root string, hashes func() bool) string {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if c.User() == "u" && string(password) == "p" {
			return nil, nil
		}
		return nil, errors.New("wrong password")
	}}
	cfg.AddHostKey(hostKey)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSFTPConn(conn, cfg, hashes)
		}
	}()

	address := listener.Addr().String()
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	writeTestFile(t, knownHosts, knownhosts.Line([]string{knownhosts.Normalize(address)}, hostKey.PublicKey())+"\n")
	host, port, _ := net.SplitHostPort(address)
	return fmt.Sprintf("type = \"sftp\"\nroot = %q\nhost = %q\nport = %q\nuser = \"u\"\npassword = \"p\"\nknown_hosts_file = %q\n",
		root, host, port, knownHosts)
}

func serveSFTPConn(conn net.Conn, cfg *ssh.ServerConfig, hashes func() bool) {
	defer func() { _ = conn.Close() }()
	_, channels, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for offered := range channels {
		channel, channelRequests, err := offered.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range channelRequests {
				switch {
				case r.Type == "subsystem":
					_ = r.Reply(true, nil)
					go serveSFTPSubsystem(channel)
				case r.Type == "exec" && len(r.Payload) > 4 && hashes():
					_ = r.Reply(true, nil)
					go serveSHA256Sum(channel, strings.Fields(string(r.Payload[4:])))
				default:
					_ = r.Reply(false, nil)
				}
			}
		}()
	}
}

func serveSFTPSubsystem(channel ssh.Channel) {
	defer func() { _ = channel.Close() }()
	if server, err := sftp.NewServer(channel); err == nil {
		_ = server.Serve()
	}
}

// serveSHA256Sum answers `sha256sum [file]` as coreutils does.
func serveSHA256Sum(channel ssh.Channel, command []string) {
	status := uint32(127)
	defer func() {
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		_ = channel.Close()
	}()
	if len(command) == 0 || command[0] != "sha256sum" {
		return
	}
	var in io.Reader = channel
	name := "-"
	if len(command) == 2 {
		file, err := os.Open(command[1])
		if err != nil {
			status = 1
			return
		}
		defer func() { _ = file.Close() }()
		in, name = file, command[1]
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, in); err != nil {
		status = 1
		return
	}
	_, _ = fmt.Fprintf(channel, "%x  %s\n", sum.Sum(nil), name)
	status = 0
}
