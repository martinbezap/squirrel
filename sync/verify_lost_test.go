package sync

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/store/storetest"
	"github.com/mbertschler/squirrel/volmark"
)

// artifactDamages are the two definite findings: the artifact is gone, or
// holds other bytes.
var artifactDamages = []struct {
	name   string
	damage func(path string, good []byte) error
}{
	{"missing", func(path string, _ []byte) error { return os.Remove(path) }},
	{"changed", func(path string, good []byte) error {
		bad := bytes.Clone(good)
		bad[0] ^= 0xff
		return os.WriteFile(path, bad, 0o644)
	}},
}

// artifactOf is the file at the destination holding body: its object, or
// under a pack threshold of 8 bytes the one pack.
func (f *nativeContentFixture) artifactOf(t *testing.T, body string) string {
	t.Helper()
	if len(body) >= 8 {
		return f.objectPath(body)
	}
	packs, err := f.store.ListRemotePacks(context.Background(), "vault")
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs = %+v, %v; want one", packs, err)
	}
	return f.atDestination(PacksDirName, hex.EncodeToString(packs[0].PackKey))
}

// recordedProof is the checksum and verification stamp of the one artifact
// the fixture's destination records.
func (f *nativeContentFixture) recordedProof(t *testing.T) (sql.NullString, sql.NullInt64) {
	t.Helper()
	ctx := context.Background()
	objects, err := f.store.ListRemoteObjects(ctx, "vault")
	if err != nil {
		t.Fatal(err)
	}
	packs, err := f.store.ListRemotePacks(ctx, "vault")
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case len(objects) == 1 && len(packs) == 0:
		return objects[0].Checksum, objects[0].VerifiedAtNs
	case len(objects) == 0 && len(packs) == 1:
		return packs[0].Checksum, packs[0].VerifiedAtNs
	}
	t.Fatalf("objects = %+v, packs = %+v; want one artifact", objects, packs)
	return sql.NullString{}, sql.NullInt64{}
}

func readArtifact(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestVerifyFindingWithdrawsProof: once a pass finds an artifact gone or
// changed, this node takes its file as unsafe and a peer that already held
// the evidence holds it as presence+size, acknowledging the alarm changes
// nothing, and a later pass that finds the right bytes again restores both.
func TestVerifyFindingWithdrawsProof(t *testing.T) {
	for _, b := range contentBackends {
		for _, shape := range pendingShapes {
			for _, d := range artifactDamages {
				t.Run(b.name+"/"+shape.name+"/"+d.name, func(t *testing.T) {
					f := setupNativeContentFixture(t, b, "8B")
					f.write(t, "a.txt", shape.first)
					f.index(t)
					f.mustPush(t)
					peer := f.newPeer(t, "a.txt")
					proven := []string{store.VerifyMethodFingerprint}
					if here, got := f.eligible(t), peer.methods(t); here != 1 || !slices.Equal(got, proven) {
						t.Fatalf("before the damage: %d safe here and the peer holds %v, want 1 and %v", here, got, proven)
					}
					checksum, _ := f.recordedProof(t)
					artifact := f.artifactOf(t, shape.first)
					good := readArtifact(t, artifact)
					if err := d.damage(artifact, good); err != nil {
						t.Fatal(err)
					}

					if rep := f.verify(t); rep.Clean() {
						t.Fatalf("rep = %+v, want a finding", rep)
					}
					if after, stamp := f.recordedProof(t); after != checksum || stamp.Valid {
						t.Errorf("proof = %v verified %v, want the checksum kept and the stamp withdrawn", after, stamp)
					}
					if n := f.eligible(t); n != 0 {
						t.Errorf("offload preview counts %d file(s) as safe, want none", n)
					}
					if advice := f.advice(t); !strings.Contains(advice, `"When nothing verified proves a file"`) {
						t.Errorf("advice = %q, want the guide's section named", advice)
					}
					if got := peer.methods(t); !slices.Equal(got, []string{store.VerifyMethodPresenceSize}) {
						t.Errorf("the peer holds %v, want presence+size", got)
					}
					ackAlarm(t, f.store, "vault")
					if n := f.eligible(t); n != 0 {
						t.Errorf("after acknowledging the alarm, %d file(s) count as safe, want none", n)
					}

					if err := os.WriteFile(artifact, good, 0o644); err != nil {
						t.Fatal(err)
					}
					if rep := f.verify(t); !rep.Clean() {
						t.Fatalf("rep = %+v, want a clean pass over the right bytes", rep)
					}
					if here, got := f.eligible(t), peer.methods(t); here != 1 || !slices.Equal(got, proven) {
						t.Errorf("after the repair: %d safe here and the peer holds %v, want 1 and %v", here, got, proven)
					}
				})
			}
		}
	}
}

// TestResetAndSyncEarnsTheProofAgain: after a finding, a destination reset
// and a sync land the content again. A push never replaces a file, so a
// changed one has to be moved away first.
func TestResetAndSyncEarnsTheProofAgain(t *testing.T) {
	for _, b := range contentBackends {
		for _, shape := range pendingShapes {
			for _, d := range artifactDamages {
				t.Run(b.name+"/"+shape.name+"/"+d.name, func(t *testing.T) {
					f := setupNativeContentFixture(t, b, "8B")
					f.write(t, "a.txt", shape.first)
					f.index(t)
					f.mustPush(t)
					artifact := f.artifactOf(t, shape.first)
					if err := d.damage(artifact, readArtifact(t, artifact)); err != nil {
						t.Fatal(err)
					}
					f.verify(t)
					if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
						t.Fatal(err)
					}

					if d.name == "changed" {
						if _, err := f.push(t, Options{}); err == nil {
							t.Fatal("a push over a changed file succeeded")
						}
						if n := f.eligible(t); n != 0 {
							t.Fatalf("offload preview counts %d file(s) as safe, want none", n)
						}
						if err := os.Rename(artifact, artifact+".damaged"); err != nil {
							t.Fatal(err)
						}
					}
					f.mustPush(t)
					if n := f.eligible(t); n != 1 {
						t.Errorf("offload preview counts %d file(s) as safe, want a.txt", n)
					}
				})
			}
		}
	}
}

// evidenceAge is the verification instant of the volume's one component.
func (f *nativeContentFixture) evidenceAge(t *testing.T) int64 {
	t.Helper()
	components, err := f.store.ListDestinationRunIDs(context.Background(), f.volumeID(t), "vault")
	if err != nil || len(components) != 1 {
		t.Fatalf("components = %+v, %v; want one", components, err)
	}
	return components[0].VerifiedAtNs.Int64
}

// TestVerifyThatCannotCheckKeepsTheProof: an sftp server that lost its hash
// command leaves an artifact unchecked, which is no finding and renews no
// evidence.
func TestVerifyThatCannotCheckKeepsTheProof(t *testing.T) {
	for _, shape := range pendingShapes {
		t.Run(shape.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, sftpContent, "8B")
			f.write(t, "a.txt", shape.first)
			f.index(t)
			f.mustPush(t)
			f.pointsAt(t, startSFTPServer(t))
			age := f.evidenceAge(t)

			if rep := f.verify(t); !rep.Clean() || rep.Unchecked != 1 {
				t.Fatalf("rep = %+v, want the artifact unchecked", rep)
			}
			if got := f.evidenceAge(t); got != age {
				t.Errorf("evidence verified at %d, want %d: a pass that hashed nothing renews none", got, age)
			}
			if _, stamp := f.recordedProof(t); !stamp.Valid {
				t.Error("the stamp was withdrawn without a finding")
			}
			proven := []string{store.VerifyMethodFingerprint}
			if got := f.newPeer(t, "a.txt").methods(t); !slices.Equal(got, proven) {
				t.Errorf("the peer holds %v, want %v", got, proven)
			}
		})
	}
}

// unreadable takes the read permission off the file at path for the rest of
// the test.
func unreadable(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
}

// TestVerifyThatFailsToReadWithdrawsProof: a pass that cannot read an
// artifact fails without an alarm, and until a later pass reads the right
// bytes this node takes its file as unsafe and a peer holds it as
// presence+size.
func TestVerifyThatFailsToReadWithdrawsProof(t *testing.T) {
	for _, b := range contentBackends {
		for _, shape := range pendingShapes {
			t.Run(b.name+"/"+shape.name, func(t *testing.T) {
				f := setupNativeContentFixture(t, b, "8B")
				f.write(t, "a.txt", shape.first)
				f.index(t)
				f.mustPush(t)
				peer := f.newPeer(t, "a.txt")
				checksum, _ := f.recordedProof(t)
				artifact := f.artifactOf(t, shape.first)
				unreadable(t, artifact)

				rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
				if err == nil || !rep.Clean() || rep.AlarmRaised {
					t.Fatalf("VerifyRemote = %+v, %v; want a failed pass without a finding", rep, err)
				}
				if after, stamp := f.recordedProof(t); after != checksum || stamp.Valid {
					t.Errorf("proof = %v verified %v, want the checksum kept and the stamp withdrawn", after, stamp)
				}
				if n := f.eligible(t); n != 0 {
					t.Errorf("safe after the failed read: %d, want none", n)
				}
				if got := peer.methods(t); !slices.Equal(got, []string{store.VerifyMethodPresenceSize}) {
					t.Errorf("the peer holds %v, want presence+size", got)
				}

				if err := os.Chmod(artifact, 0o644); err != nil {
					t.Fatal(err)
				}
				f.verify(t)
				proven := []string{store.VerifyMethodFingerprint}
				if here, got := f.eligible(t), peer.methods(t); here != 1 || !slices.Equal(got, proven) {
					t.Errorf("after reading it again: %d safe here and the peer holds %v, want 1 and %v", here, got, proven)
				}
			})
		}
	}
}

// TestVerifyOverADyingSFTPConnectionChangesNothing: a connection that drops
// in the middle of a sweep ends the pass, and the files it had not read yet
// keep their proof.
func TestVerifyOverADyingSFTPConnectionChangesNothing(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContent, "1B")
	srv := startSFTPServer(t)
	srv.runsHashCommands(map[string]string{"sha256sum": "sha256"})
	f.pointsAt(t, srv)
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		f.write(t, name, "content of "+name)
	}
	f.index(t)
	f.mustPush(t)
	age := f.evidenceAge(t)
	srv.diesOnHash(2)

	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err == nil || !rep.Clean() || rep.AlarmRaised || strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("VerifyRemote = %+v, %v; want the pass ended by the lost connection", rep, err)
	}
	if n := f.eligible(t); n != 4 {
		t.Errorf("offload preview counts %d file(s) as safe, want all four", n)
	}
	if got := f.evidenceAge(t); got != age {
		t.Errorf("evidence verified at %d, want %d", got, age)
	}
}

// TestVerifyThatAbortsKeepsItsFindings: a pass that fails on an unreadable
// pack after finding an object gone has withdrawn that object's proof and
// demoted the evidence.
func TestVerifyThatAbortsKeepsItsFindings(t *testing.T) {
	f, _ := pushed(t, "8B", map[string]string{"a.txt": "a larger file", "b.txt": "alpha"})
	peer := f.newPeer(t, "a.txt")
	if err := os.Remove(f.objectPath("a larger file")); err != nil {
		t.Fatal(err)
	}
	unreadable(t, f.artifactOf(t, "alpha"))

	if _, err := VerifyRemote(context.Background(), f.store, f.pair.Destination); err == nil {
		t.Fatal("want the pass to fail")
	}
	if n := f.eligible(t); n != 0 {
		t.Errorf("offload preview counts %d file(s) as safe, want none", n)
	}
	demoted := []string{store.VerifyMethodPresenceSize}
	if got := peer.methods(t); !slices.Equal(got, demoted) {
		t.Errorf("the peer holds %v, want %v", got, demoted)
	}
}

// TestVerifyRefusesAnEmptiedRootAfterAFailedPush: a push that failed leaves
// upload records without a successful sync. A root without the volume's
// marker still fails the pass and loses no proof.
func TestVerifyRefusesAnEmptiedRootAfterAFailedPush(t *testing.T) {
	f := setupNativeContentFixture(t, localContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.write(t, "b.txt", "bravo")
	f.index(t)
	f.write(t, "b.txt", "BRAVO")
	if _, err := f.push(t, Options{}); err == nil {
		t.Fatal("want the push of a drifted file to fail")
	}
	if err := os.RemoveAll(f.dst); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.dst, 0o755); err != nil {
		t.Fatal(err)
	}

	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err == nil || !strings.Contains(err.Error(), "nothing was checked") || rep.AlarmRaised {
		t.Fatalf("VerifyRemote = %+v, %v; want the pass refused without an alarm", rep, err)
	}
	if _, stamp := f.recordedProof(t); !stamp.Valid {
		t.Error("the stamp was withdrawn although nothing was checked")
	}
	if _, err := os.Stat(f.atDestination(ObjectsDirName)); !os.IsNotExist(err) {
		t.Errorf("verify wrote to the destination: %v", err)
	}
}

// TestVerifyReportsAMissingPack: a recorded pack that is gone is named on the
// report and raises the alarm.
func TestVerifyReportsAMissingPack(t *testing.T) {
	for _, b := range contentBackends {
		t.Run(b.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, b, "8B")
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			artifact := f.artifactOf(t, "alpha")
			packs, err := f.store.ListRemotePacks(context.Background(), "vault")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(artifact); err != nil {
				t.Fatal(err)
			}

			rep := f.verify(t)
			want := []string{hex.EncodeToString(packs[0].PackKey)}
			if !slices.Equal(rep.PacksMissing, want) || rep.PacksVerified != 0 || !rep.AlarmRaised {
				t.Errorf("rep = %+v, want the pack %v missing and the alarm raised", rep, want)
			}
		})
	}
}

// advice is what the offload refusal of the fixture's first blocked file says
// to do.
func (f *nativeContentFixture) advice(t *testing.T) string {
	t.Helper()
	rep, err := offload.Offload(context.Background(), f.store, f.src, offload.Options{KeyRefusal: everyKeyChecked,
		Name: "pics", Paths: []string{"."}, Require: []string{"vault"}, RequireDests: declared(f.pair.Destination), Looks: looking(declared(f.pair.Destination), f.src), DryRun: true,
	})
	if err != nil {
		t.Fatalf("offload: %v", err)
	}
	for _, r := range rep.Results {
		for _, failure := range r.Failures {
			return failure.Advice
		}
	}
	return ""
}

// TestRefusalOfAnUnfingerprintedFileNamesItsGuide: a sync alone does not
// send a file that landed without a fingerprint again. Once the server runs
// its hash command, a destination reset and a sync on the same root do.
func TestRefusalOfAnUnfingerprintedFileNamesItsGuide(t *testing.T) {
	for _, shape := range pendingShapes {
		t.Run(shape.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, sftpContent, "8B")
			srv := startSFTPServer(t)
			f.pointsAt(t, srv)
			f.write(t, "a.txt", shape.first)
			f.index(t)
			f.mustPush(t)
			srv.runsHashCommands(map[string]string{"sha256sum": "sha256"})
			f.mustPush(t)

			if n := f.eligible(t); n != 0 {
				t.Fatalf("offload preview counts %d file(s) as safe after a sync alone, want none", n)
			}
			advice := f.advice(t)
			if !strings.Contains(advice, `"When nothing verified proves a file"`) {
				t.Errorf("advice = %q, want the guide's section named", advice)
			}
			if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
				t.Fatal(err)
			}
			f.mustPush(t)
			if n := f.eligible(t); n != 1 {
				t.Errorf("offload preview counts %d file(s) as safe, want a.txt", n)
			}
		})
	}
}

// TestVerifyKeepsAnAlarmItCannotRecheck: the alarm stands when the damaged
// artifact is still there but the pass did not check it. After a destination
// reset dropped its record the pass is clean, and without the hash it was
// recorded under it reports the loss again.
func TestVerifyKeepsAnAlarmItCannotRecheck(t *testing.T) {
	reset := func(t *testing.T, f *nativeContentFixture) {
		if _, _, err := f.store.ResetDestination(context.Background(), "vault"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.push(t, Options{}); err == nil {
			t.Fatal("a push over a changed pack succeeded")
		}
	}
	noHash := func(t *testing.T, f *nativeContentFixture) { f.pointsAt(t, startSFTPServer(t)) }
	for name, blind := range map[string]struct {
		loseSight func(t *testing.T, f *nativeContentFixture)
		clean     bool
	}{"reset": {reset, true}, "no hash": {noHash, false}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := setupNativeContentFixture(t, sftpContent, "8B")
			f.write(t, "a.txt", "a larger file")
			f.write(t, "b.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			artifact := f.artifactOf(t, "alpha")
			bad := readArtifact(t, artifact)
			bad[0] ^= 0xff
			if err := os.WriteFile(artifact, bad, 0o644); err != nil {
				t.Fatal(err)
			}
			if rep := f.verify(t); !rep.AlarmRaised {
				t.Fatalf("rep = %+v, want the alarm raised", rep)
			}
			blind.loseSight(t, f)

			rep := f.verify(t)
			if rep.Clean() != blind.clean || rep.AlarmCleared || (rep.AlarmKept != "") != blind.clean {
				t.Errorf("rep = %+v, want clean = %t and the alarm standing", rep, blind.clean)
			}
			if _, err := f.store.GetDestinationAlarm(ctx, "vault"); err != nil {
				t.Errorf("standing alarm: %v", err)
			}
		})
	}
}

// TestVerifyGoesOnPastAFileItCannotRead: one unreadable artifact hides no
// other loss. The pass records what is missing, raises the alarm and then
// fails, and the unreadable one stops counting too.
func TestVerifyGoesOnPastAFileItCannotRead(t *testing.T) {
	f, _ := pushed(t, "8B", map[string]string{"a.txt": "a larger file", "b.txt": "another larger file", "c.txt": "alpha"})
	age := f.evidenceAge(t)
	unreadable(t, f.objectPath("a larger file"))
	if err := os.Remove(f.objectPath("another larger file")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.atDestination(PacksDirName)); err != nil {
		t.Fatal(err)
	}

	rep, err := VerifyRemote(context.Background(), f.store, f.pair.Destination)
	if err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("err = %v, want the pass to fail on the unreadable file", err)
	}
	if len(rep.Missing) != 1 || len(rep.PacksMissing) != 1 || !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the missing object and pack found and the alarm raised", rep)
	}
	if n := f.eligible(t); n != 0 {
		t.Errorf("offload preview counts %d file(s) as safe, want none", n)
	}
	if got := f.evidenceAge(t); got != age {
		t.Errorf("evidence verified at %d, want %d: a failed pass renews none", got, age)
	}
}

// goneTransport answers no read: the disk or the server is gone.
type goneTransport struct{ transport }

func (goneTransport) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errInjectedCrash
}

// TestVerifyStopsWhenTheRootIsGone: a read that fails on a root that no
// longer shows its marker ends the sweep at once.
func TestVerifyStopsWhenTheRootIsGone(t *testing.T) {
	f, _ := pushed(t, "8B", map[string]string{"a.txt": "a larger file"})
	tr, _, err := openReadOnly(context.Background(), f.pair.Destination)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	rows, err := f.store.ListRemoteObjects(context.Background(), "vault")
	if err != nil {
		t.Fatal(err)
	}
	src := transportChecksums{tr: goneTransport{tr}, dest: f.pair.Destination, volumes: []string{"pics"}}
	pass := &packedPass{s: f.store, dest: f.pair.Destination, names: testNames(), rep: &RemoteVerifyReport{}, lostIn: map[int64]bool{}}

	if err := pass.verifyObjects(context.Background(), src, rows); !errors.Is(err, errInjectedCrash) {
		t.Fatalf("verifyObjects = %v, want the sweep ended by the read error", err)
	}
}

// vanishingRoot takes the destination root away as the first copy of the
// volume is looked at, as a server that loses its disk in the middle of a
// pass does.
type vanishingRoot struct {
	transport
	vanish func()
}

func (v vanishingRoot) Stat(ctx context.Context, name string) (entry, error) {
	v.vanish()
	return v.transport.Stat(ctx, name)
}

func (v vanishingRoot) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	if path.Base(name) != volmark.MarkerName {
		v.vanish()
	}
	return v.transport.Get(ctx, name)
}

// TestVerifyOfAMirrorStopsWhenTheRootGoesMidPass: a copy that reads as
// missing because the root is gone is no finding, whether the pass was
// looking at it or re-reading it.
func TestVerifyOfAMirrorStopsWhenTheRootGoesMidPass(t *testing.T) {
	sweeps := map[string]func(ctx context.Context, p *mirrorPass, tr transport, c mirrorCopy) error{
		"stat": func(ctx context.Context, p *mirrorPass, tr transport, c mirrorCopy) error {
			_, err := p.statCopy(ctx, tr, c)
			return err
		},
		"re-read": func(ctx context.Context, p *mirrorPass, tr transport, c mirrorCopy) error {
			return p.rereadCopies(ctx, tr, []mirrorCopy{c})
		},
	}
	for _, b := range mirrorBackends {
		for name, sweep := range sweeps {
			t.Run(b.name+"/"+name, func(t *testing.T) {
				ctx := context.Background()
				f := setupMirrorFixtureOn(t, b)
				f.write(t, "a.txt", "alpha")
				f.index(t)
				f.mustPush(t)
				rows, err := f.store.ListStoredRemotePaths(ctx, "usb")
				if err != nil {
					t.Fatal(err)
				}
				raw, _, err := openReadOnly(ctx, f.pair.Destination)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = raw.Close() }()
				tr := vanishingRoot{transport: raw, vanish: func() { _ = os.RemoveAll(f.dst) }}
				rep := RemoteVerifyReport{Destination: "usb"}
				pass := &mirrorPass{s: f.store, dest: f.pair.Destination, rep: &rep, lostIn: map[int64]bool{}}

				err = sweep(ctx, pass, tr, mirrorCopy{StoredRemotePath: rows[0], name: storedCopyName(rows[0])})
				if err == nil || !rep.Clean() {
					t.Errorf("sweep = %v, rep = %+v; want the pass ended without a finding", err, rep)
				}
				if lost := f.lostPaths(t); len(lost) != 0 {
					t.Errorf("lost = %v, want every record untouched", lost)
				}
			})
		}
	}
}

// TestVerifyReapedPassLeavesANewerAlarm: the agent's start marks a running
// pass aborted, and that pass, ending without a finding, clears nothing a
// newer one raised.
func TestVerifyReapedPassLeavesANewerAlarm(t *testing.T) {
	ctx := context.Background()
	f, _ := pushed(t, "8B", map[string]string{"a.txt": "a larger file", "b.txt": "alpha"})
	reaped, err := f.store.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := storetest.EndRunningRuns(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.objectPath("a larger file")); err != nil {
		t.Fatal(err)
	}
	if rep := f.verify(t); !rep.AlarmRaised {
		t.Fatalf("rep = %+v, want the alarm raised", rep)
	}

	old := RemoteVerifyReport{Destination: "vault", RunID: reaped}
	if err := recordVerifyOutcome(ctx, f.store, &old, nil); !errors.Is(err, store.ErrAlreadyFinished) {
		t.Fatalf("recordVerifyOutcome = %v, want ErrAlreadyFinished", err)
	}
	if _, err := f.store.GetDestinationAlarm(ctx, "vault"); err != nil || old.AlarmCleared {
		t.Errorf("alarm = %v, cleared = %t; want it standing", err, old.AlarmCleared)
	}
}
