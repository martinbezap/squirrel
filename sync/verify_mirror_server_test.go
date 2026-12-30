package sync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
)

var (
	hashingServer   = map[string]string{"sha256sum": "sha256", "xargs": "xargs"}
	serverNoXargs   = map[string]string{"sha256sum": "sha256"}
	serverNoCommand map[string]string
)

// serverMirror is a mirror fixture on an sftp server that runs commands.
func serverMirror(t *testing.T, commands map[string]string) (*mirrorFixture, *sftpTestServer) {
	t.Helper()
	var srv *sftpTestServer
	f := setupMirrorFixtureOn(t, mirrorBackend{"sftp", func(t *testing.T, dst string) string {
		srv = startSFTPServer(t)
		srv.runsHashCommands(commands)
		return srv.settings(t, dst)
	}})
	return f, srv
}

// pushFiles writes, indexes and pushes the files.
func (f *mirrorFixture) pushFiles(t *testing.T, files map[string]string) Report {
	t.Helper()
	for rel, body := range files {
		f.write(t, rel, body)
	}
	f.index(t)
	return f.mustPush(t)
}

func (f *mirrorFixture) offloadGated(t *testing.T) offload.Report {
	t.Helper()
	dests := declared(f.pair.Destination)
	rep, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{
		Name: "pics", Paths: []string{"."}, Require: []string{"usb"}, RequireDests: dests, Looks: looking(dests, f.src),
	})
	if err != nil {
		t.Fatalf("offload: %v", err)
	}
	return rep
}

// onSource is which of the files offload left on the source.
func (f *mirrorFixture) onSource(t *testing.T, names ...string) []string {
	t.Helper()
	var out []string
	for _, rel := range names {
		if _, err := os.Stat(f.source(rel)); err == nil {
			out = append(out, rel)
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return out
}

// damageKeepingTime changes a destination file's bytes behind its size and
// mtime.
func (f *mirrorFixture) damageKeepingTime(t *testing.T, rel string) {
	t.Helper()
	info, err := os.Stat(f.dest(rel))
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(f.dest(rel))
	if err != nil {
		t.Fatal(err)
	}
	body[0] ^= 0xff
	overwriteKeepingTime(t, f.dest(rel), string(body), info.ModTime())
}

func (f *mirrorFixture) checkNoViewProbe(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(f.dest(StagingDirName + "/" + viewProbePrefix + "*"))
	if err != nil || len(left) != 0 {
		t.Errorf("view probes left = %v, %v; want none", left, err)
	}
}

func (f *mirrorFixture) checkAlgo(t *testing.T, algo string) {
	t.Helper()
	for _, r := range f.rows(t) {
		if r.ChecksumAlgo.String != algo {
			t.Errorf("%s records %q, want %q", r.Path, r.ChecksumAlgo.String, algo)
		}
	}
}

// TestSFTPMirrorProvesItsFilesOnTheServer: a push has the server hash each
// staged file, which makes the mirror gate offload, and a pass has the server
// hash every copy again, reading none.
func TestSFTPMirrorProvesItsFilesOnTheServer(t *testing.T) {
	f, _ := serverMirror(t, hashingServer)
	rep := f.pushFiles(t, map[string]string{"a.txt": "alpha", "2024/b.txt": "bravo"})
	if rep.Fingerprints != 2 || len(rep.Warnings) != 0 {
		t.Fatalf("push: fingerprints=%d warnings=%v, want both hashed", rep.Fingerprints, rep.Warnings)
	}
	f.checkAlgo(t, store.ChecksumAlgoSHA256)
	if comps := volumeComponents(t, f.store, "pics", "usb"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodFingerprint {
		t.Fatalf("vector = %+v, want fingerprint-verified", comps)
	}
	if rep := f.verify(t); !rep.Clean() || rep.PathsHashed != 2 || rep.PathsReread != 0 {
		t.Fatalf("rep = %+v, want both copies hashed on the server", rep)
	}
	f.checkNoViewProbe(t)

	f.damageKeepingTime(t, "2024/b.txt")
	found := f.verify(t)
	if !slices.Equal(found.PathsChanged, []string{"pics/2024/b.txt"}) || found.PathsHashed != 1 || !found.AlarmRaised {
		t.Fatalf("rep = %+v, want b.txt found changed", found)
	}
	f.offloadGated(t)
	if left := f.onSource(t, "a.txt", "2024/b.txt"); !slices.Equal(left, []string{"2024/b.txt"}) {
		t.Fatalf("left on the source = %v, want only the damaged copy's file", left)
	}
}

// staleCopy is a server whose commands see a copy of the root as it was, as
// behind a chroot that holds for sftp alone.
func staleCopy(t *testing.T, f *mirrorFixture, srv *sftpTestServer) {
	t.Helper()
	stale := filepath.Join(t.TempDir(), "stale")
	if err := os.CopyFS(stale, os.DirFS(f.dst)); err != nil {
		t.Fatal(err)
	}
	srv.answersXargsWith(func(names []string, out io.Writer) uint32 {
		status := uint32(0)
		for _, name := range names {
			body, err := os.ReadFile(strings.Replace(name, f.dst, stale, 1))
			if err != nil {
				status = 123
				continue
			}
			_, _ = fmt.Fprintf(out, "%x  %s\n", sha256.Sum256(body), name)
		}
		return status
	})
}

// TestSFTPMirrorVerifyFindsDamageOnEveryServer: whatever the server's
// commands do, a copy damaged behind its size and mtime is found, and none
// that is intact is called lost.
func TestSFTPMirrorVerifyFindsDamageOnEveryServer(t *testing.T) {
	cases := map[string]struct {
		commands map[string]string
		arrange  func(t *testing.T, f *mirrorFixture, srv *sftpTestServer)
	}{
		"xargs":        {commands: hashingServer},
		"no xargs":     {commands: serverNoXargs},
		"no commands":  {commands: serverNoCommand},
		"another hash": {commands: map[string]string{"sha256sum": "blake3", "xargs": "xargs"}},
		"nonsense": {commands: hashingServer, arrange: func(_ *testing.T, _ *mirrorFixture, srv *sftpTestServer) {
			srv.answersXargsWith(func(names []string, out io.Writer) uint32 {
				for _, name := range names {
					_, _ = fmt.Fprintf(out, "banana\n%064d  %s\n", 0, name)
				}
				return 0
			})
		}},
		"commands see another folder": {commands: hashingServer, arrange: staleCopy},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, srv := serverMirror(t, c.commands)
			f.pushFiles(t, map[string]string{"a.txt": "alpha", "b.txt": "bravo"})
			if rep := f.verify(t); !rep.Clean() {
				t.Fatalf("rep = %+v, want a clean pass", rep)
			}
			if c.arrange != nil {
				c.arrange(t, f, srv)
			}
			f.damageKeepingTime(t, "b.txt")

			var changed []string
			for range 2 {
				changed = append(changed, f.verify(t).PathsChanged...)
			}

			if !slices.Equal(changed, []string{"pics/b.txt"}) {
				t.Fatalf("changed = %v, want pics/b.txt alone", changed)
			}
			f.requireVerified(t, "a.txt", true)
			f.checkNoViewProbe(t)
		})
	}
}

// TestSFTPMirrorServerHashCanOnlyConfirm: a server that answers the view probe
// right and then gives wrong digests marks no good copy lost: the pass reads
// each one, and the read decides.
func TestSFTPMirrorServerHashCanOnlyConfirm(t *testing.T) {
	f, srv := serverMirror(t, hashingServer)
	f.pushFiles(t, map[string]string{"a.txt": "alpha", "b.txt": "bravo"})
	srv.answersXargsWith(func(names []string, out io.Writer) uint32 {
		if isViewProbe(names[0]) {
			return srv.sumFiles(names, out)
		}
		for _, name := range names {
			_, _ = fmt.Fprintf(out, "%064d  %s\n", 0, name)
		}
		return 0
	})

	rep := f.verify(t)

	if !rep.Clean() || rep.PathsReread != 2 || rep.PathsHashed != 0 {
		t.Fatalf("rep = %+v, want both copies read and found good", rep)
	}
}

// TestSFTPMirrorCopyThatVanishesBeforeTheHash: a file gone between the list and
// the hash fails the command; the others it answered for still count.
func TestSFTPMirrorCopyThatVanishesBeforeTheHash(t *testing.T) {
	f, srv := serverMirror(t, hashingServer)
	f.pushFiles(t, map[string]string{"a.txt": "alpha", "b.txt": "bravo"})
	srv.answersXargsWith(func(names []string, out io.Writer) uint32 {
		if !isViewProbe(names[0]) {
			f.remove(t, f.dest("b.txt"))
		}
		return srv.sumFiles(names, out)
	})

	rep := f.verify(t)

	if !slices.Equal(rep.PathsMissing, []string{"pics/b.txt"}) || rep.PathsHashed != 1 {
		t.Fatalf("rep = %+v, want b.txt missing and a.txt confirmed", rep)
	}
}

// TestSFTPMirrorOutputCutOffInAName: the answer for "xy" cut off after "x" has
// the form of an answer for "x", with the digest x held. It lacks its line
// break, so x, damaged, is read and found changed.
func TestSFTPMirrorOutputCutOffInAName(t *testing.T) {
	f, srv := serverMirror(t, hashingServer)
	f.pushFiles(t, map[string]string{"x": "same"})
	f.pushFiles(t, map[string]string{"xy": "same"})
	f.damageKeepingTime(t, "x")
	srv.answersXargsWith(func(names []string, out io.Writer) uint32 {
		if isViewProbe(names[0]) {
			return srv.sumFiles(names, out)
		}
		_, _ = fmt.Fprintf(out, "%x  %s", sha256.Sum256([]byte("same")), f.dest("x"))
		return 1
	})

	rep := f.verify(t)

	if !slices.Equal(rep.PathsChanged, []string{"pics/x"}) || rep.PathsHashed != 0 {
		t.Fatalf("rep = %+v, want x found changed and nothing confirmed by the cut line", rep)
	}
}

func TestParseSumLines(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	sent := map[string]string{"/r/x": "x", "/r/xy": "xy", "./r/z z": "z z"}
	cases := map[string]struct {
		out  string
		want map[string]string
	}{
		"both separators":     {a + "  /r/x\n" + b + " */r/xy\n", map[string]string{"x": a, "xy": b}},
		"a space in the name": {a + "  ./r/z z\n", map[string]string{"z z": a}},
		"upper case":          {strings.ToUpper(a) + "  /r/x\n", map[string]string{"x": a}},
		"no line break":       {a + "  /r/x", map[string]string{}},
		"cut in a name":       {a + "  /r/x\n" + b + "  /r/x", map[string]string{"x": a}},
		"one space":           {a + " /r/x\n", map[string]string{}},
		"a name not sent":     {a + "  /r/w\n", map[string]string{}},
		"a short digest":      {a[1:] + "  /r/x\n", map[string]string{}},
		"a long digest":       {a + "a  /r/x\n", map[string]string{}},
		"not hexadecimal":     {strings.Repeat("g", 64) + "  /r/x\n", map[string]string{}},
		"an escaped line":     {`\` + a + "  /r/x\n", map[string]string{}},
		"something in front":  {"hello " + a + "  /r/x\n", map[string]string{}},
		"a carriage return":   {a + "  /r/x\r\n", map[string]string{}},
		"two different":       {a + "  /r/x\n" + b + "  /r/x\n" + a + "  /r/x\n", map[string]string{}},
		"twice the same":      {a + "  /r/x\n" + a + "  /r/x\n", map[string]string{"x": a}},
		"noise between":       {"warning\n\n" + a + "  /r/x\nbye\n", map[string]string{"x": a}},
	}
	for name, c := range cases {
		if got := parseSumLines(c.out, sent); !maps.Equal(got, c.want) {
			t.Errorf("%s: parseSumLines(%q) = %v, want %v", name, c.out, got, c.want)
		}
	}
}

// difficultNames are file names a shell or sha256sum could take for something
// else.
var difficultNames = []string{
	"it's.txt", `say "hi".txt`, "a;touch PWNED.txt", "$(touch PWNED).txt", "`touch PWNED`.txt",
	"a|touch PWNED", "a&&touch PWNED", "> PWNED", "-rf", "--help", "sub/-n", " lead", "trail ", "two  spaces",
	"*", "?", "~", "{a,b}", "!x", "#x", "%h", "ünïcode.txt",
}

// namesReadBack are never sent to the server.
var namesReadBack = []string{"line\nbreak", `back\slash`, "carriage\rreturn", strings.Repeat("0", 64) + "  x\n"}

// TestSFTPMirrorDifficultNamesThroughShells: under every login shell the
// server hashes the difficult names it is sent, the others are read back,
// damage is found in all of them and nothing runs.
func TestSFTPMirrorDifficultNamesThroughShells(t *testing.T) {
	for _, program := range []string{"sha256sum", "xargs"} {
		if _, err := exec.LookPath(program); err != nil {
			t.Skipf("no %s on this machine", program)
		}
	}
	for _, shell := range []string{"sh", "bash", "zsh", "fish", "csh"} {
		t.Run(shell, func(t *testing.T) {
			program, err := exec.LookPath(shell)
			if err != nil {
				t.Skipf("no %s on this machine", shell)
			}
			f, srv := serverMirror(t, serverNoCommand)
			files := map[string]string{}
			for i, name := range append(slices.Clone(difficultNames), namesReadBack...) {
				files[name] = fmt.Sprint("content ", i)
			}
			f.pushFiles(t, files)
			f.verify(t)
			srv.mu.Lock()
			srv.shell = program
			srv.mu.Unlock()

			rep := f.verify(t)
			if !rep.Clean() || rep.PathsHashed != len(difficultNames) || rep.PathsReread == 0 {
				t.Fatalf("rep = %+v, want %d hashed on the server and the rest read", rep, len(difficultNames))
			}
			for name := range files {
				f.damageKeepingTime(t, name)
			}
			var changed []string
			for range 2 * len(namesReadBack) {
				changed = append(changed, f.verify(t).PathsChanged...)
			}

			want := make([]string, 0, len(files))
			for name := range files {
				want = append(want, path.Join("pics", name))
			}
			slices.Sort(want)
			slices.Sort(changed)
			if !slices.Equal(changed, want) {
				t.Fatalf("changed = %q, want every file, %q", changed, want)
			}
			for _, dir := range []string{".", f.dst, f.dest("."), f.dest("sub")} {
				if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
					t.Fatalf("a file name ran a command: PWNED in %s", dir)
				}
			}
		})
	}
}

// TestSFTPMirrorProvesWhatAPushLeftUnproven: copies with no fingerprint, as an
// older squirrel or a server without commands left them, are proven by verify
// with no upload, and the server hashes them from then on.
func TestSFTPMirrorProvesWhatAPushLeftUnproven(t *testing.T) {
	f, srv := serverMirror(t, serverNoCommand)
	rep := f.pushFiles(t, map[string]string{"a.txt": "alpha", "b.txt": "bravo"})
	if rep.Status != store.RunStatusSuccess || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "2 file(s) landed without a hash") {
		t.Fatalf("push: status=%q warnings=%v, want success and one warning", rep.Status, rep.Warnings)
	}
	f.offloadGated(t)
	if left := f.onSource(t, "a.txt", "b.txt"); len(left) != 2 {
		t.Fatalf("left on the source = %v, want both files that were never checked", left)
	}
	srv.runsHashCommands(hashingServer)

	first := f.verify(t)

	if !first.Clean() || first.PathsReread != 2 || first.PathsHashed != 0 {
		t.Fatalf("rep = %+v, want both copies read back", first)
	}
	f.checkAlgo(t, store.ChecksumAlgoSHA256)
	if comps := volumeComponents(t, f.store, "pics", "usb"); len(comps) != 1 || comps[0].VerifyMethod != store.VerifyMethodFingerprint {
		t.Fatalf("vector = %+v, want fingerprint-verified", comps)
	}
	if second := f.verify(t); second.PathsHashed != 2 || second.PathsReread != 0 {
		t.Fatalf("rep = %+v, want both copies hashed on the server", second)
	}
	f.offloadGated(t)
	if left := f.onSource(t, "a.txt", "b.txt"); len(left) != 0 {
		t.Fatalf("left on the source = %v, want both freed", left)
	}
}

// TestSFTPMirrorRootTheCommandLineMayNotCarry: without xargs, a root with a
// space in it gets no hash at push. verify, which sends names on the command's
// input, proves the copies and has the server hash them from then on.
func TestSFTPMirrorRootTheCommandLineMayNotCarry(t *testing.T) {
	f, srv := serverMirror(t, serverNoXargs)
	spaced := filepath.Join(t.TempDir(), "my backup")
	if err := os.Rename(f.dst, spaced); err != nil {
		t.Fatal(err)
	}
	f.dst, f.pair.Destination.Root = spaced, spaced
	rep := f.pushFiles(t, map[string]string{"a.txt": "alpha"})
	if len(rep.Warnings) != 1 || rep.Fingerprints != 0 {
		t.Fatalf("push: fingerprints=%d warnings=%v, want none and a warning", rep.Fingerprints, rep.Warnings)
	}
	srv.runsHashCommands(hashingServer)
	srv.mu.Lock()
	srv.shell = "/bin/sh"
	srv.mu.Unlock()
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("no sha256sum on this machine")
	}
	if first := f.verify(t); !first.Clean() || first.PathsReread != 1 {
		t.Fatalf("rep = %+v, want the copy read", first)
	}
	if second := f.verify(t); second.PathsHashed != 1 || second.PathsReread != 0 {
		t.Fatalf("rep = %+v, want the copy hashed on the server", second)
	}
}

// reachOnDisk points the destination's name at the same root as a local disk.
func (f *mirrorFixture) reachOnDisk(t *testing.T) {
	t.Helper()
	dest := *f.pair.Destination
	dest.Type, dest.Params = "local", nil
	f.pair.Destination = &dest
}

// TestMirrorKeepsItsFingerprintAcrossSFTPAndDisk: a row keeps the algorithm it
// records when the destination changes between a disk and sftp, and a pass
// checks it by reading.
func TestMirrorKeepsItsFingerprintAcrossSFTPAndDisk(t *testing.T) {
	cases := map[string]struct {
		start func(t *testing.T) *mirrorFixture
		move  func(f *mirrorFixture, t *testing.T)
		algo  string
	}{
		"disk then sftp": {
			start: func(t *testing.T) *mirrorFixture { return setupMirrorFixture(t) },
			move:  (*mirrorFixture).reachOverSFTPHashing,
			algo:  store.ChecksumAlgoBlake3,
		},
		"sftp then disk": {
			start: func(t *testing.T) *mirrorFixture {
				f, _ := serverMirror(t, hashingServer)
				return f
			},
			move: (*mirrorFixture).reachOnDisk,
			algo: store.ChecksumAlgoSHA256,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := c.start(t)
			f.write(t, "a.txt", "alpha")
			wholeSeconds := time.Unix(1_700_000_000, 0) // the precision sftp reports
			if err := os.Chtimes(f.source("a.txt"), wholeSeconds, wholeSeconds); err != nil {
				t.Fatal(err)
			}
			f.index(t)
			f.mustPush(t)
			c.move(f, t)

			if rep := f.verify(t); !rep.Clean() || rep.PathsReread != 1 || rep.PathsHashed != 0 || rep.Unchecked != 0 {
				t.Fatalf("rep = %+v, want the copy read and confirmed", rep)
			}
			f.checkAlgo(t, c.algo)
			f.requireVerified(t, "a.txt", true)
			f.damageKeepingTime(t, "a.txt")
			if rep := f.verify(t); len(rep.PathsChanged) != 1 {
				t.Fatalf("rep = %+v, want the damage found", rep)
			}
		})
	}
}

func (f *mirrorFixture) reachOverSFTPHashing(t *testing.T) {
	t.Helper()
	f.reachOverSFTPServing(t, hashingServer)
}

// TestSFTPMirrorWrongHashAtPushReplacesNothing: a staged file the server hashes
// differently, asked about alone, fails its path before the version there moves.
func TestSFTPMirrorWrongHashAtPushReplacesNothing(t *testing.T) {
	f, _ := serverMirror(t, serverNoXargs)
	f.pushFiles(t, map[string]string{"a.txt": "v1"})
	f.write(t, "a.txt", "v2")
	f.index(t)

	rep, err := f.pushVia(t, Options{}, func(tr transport) transport { return lyingHashTransport{tr} })

	if err == nil || rep.Status != store.RunStatusFailed {
		t.Fatalf("push: status=%q err=%v, want a failed run", rep.Status, err)
	}
	if got := f.readDest(t, "a.txt"); got != "v1" {
		t.Fatalf("destination holds %q, want v1 left in place", got)
	}
	if rows := f.rows(t); len(rows) != 1 || rows[0].State != store.RemotePathLive {
		t.Fatalf("rows = %+v, want the one live v1", rows)
	}
}

// TestSFTPMirrorVerifyStopsDuringAHash: cancelling ends a pass whose command is
// at work.
func TestSFTPMirrorVerifyStopsDuringAHash(t *testing.T) {
	f, srv := serverMirror(t, hashingServer)
	f.pushFiles(t, map[string]string{"a.txt": "alpha"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	srv.answersXargsWith(func(names []string, out io.Writer) uint32 {
		if isViewProbe(names[0]) {
			return srv.sumFiles(names, out)
		}
		cancel()
		<-release
		return 0
	})
	done := make(chan error, 1)
	go func() {
		_, err := VerifyRemote(ctx, f.store, f.pair.Destination)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("VerifyRemote = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the pass went on waiting for the command")
	}
}

// TestSFTPMirrorOffloadNeedsTheProvenCopy: after the server proved a file,
// offload keeps it when the copy changed its size or time, was replaced, lies
// on a root without its marker, or the destination was reset, and when the
// file here changed since.
func TestSFTPMirrorOffloadNeedsTheProvenCopy(t *testing.T) {
	later := time.Now().Add(time.Hour)
	cases := map[string]func(t *testing.T, f *mirrorFixture){
		"the copy grew": func(t *testing.T, f *mirrorFixture) { overwrite(t, f.dest("a.txt"), "alphabet") },
		"the copy was replaced": func(t *testing.T, f *mirrorFixture) {
			overwriteKeepingTime(t, f.dest("a.txt"), "other", later)
		},
		"the copy is gone": func(t *testing.T, f *mirrorFixture) { f.remove(t, f.dest("a.txt")) },
		"another root without the marker": func(t *testing.T, f *mirrorFixture) {
			if err := os.RemoveAll(f.dest(".")); err != nil {
				t.Fatal(err)
			}
		},
		"the file here changed": func(t *testing.T, f *mirrorFixture) {
			f.write(t, "a.txt", "omega")
			f.index(t)
		},
		"the destination was reset": func(t *testing.T, f *mirrorFixture) {
			if _, _, err := f.store.ResetDestination(context.Background(), "usb"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := serverMirror(t, hashingServer)
			f.pushFiles(t, map[string]string{"a.txt": "alpha"})
			f.verify(t)
			change(t, f)

			rep := f.offloadGated(t)

			if rep.Offloaded != 0 || len(f.onSource(t, "a.txt")) != 1 {
				t.Fatalf("offload = %+v, want a.txt kept", rep)
			}
		})
	}
}

// TestPushLeavesAViewProbeAlone: a verify pass running at the same time wrote
// it, and removes it itself.
func TestPushLeavesAViewProbeAlone(t *testing.T) {
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	probe := f.dest(StagingDirName + "/" + viewProbePrefix + strings.Repeat("a", 64))
	if err := os.MkdirAll(filepath.Dir(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(probe, []byte("random"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := f.mustPush(t)

	if len(rep.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", rep.Warnings)
	}
	if _, err := os.Stat(probe); err != nil {
		t.Errorf("the view probe: %v, want it left", err)
	}
}
