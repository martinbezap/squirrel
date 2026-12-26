package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// verifyLost runs one verify pass that is expected to find something wrong, or
// to be clean.
func (f *nativeContentFixture) verifyLost(t *testing.T, clean bool) RemoteVerifyReport {
	t.Helper()
	rep := f.verify(t)
	if rep.Clean() != clean {
		t.Fatalf("verify = %+v, want clean = %t", rep, clean)
	}
	return rep
}

// ack acknowledges the alarm of vault and returns how many losses it covered.
func (f *nativeContentFixture) ack(t *testing.T) int {
	t.Helper()
	losses, err := f.store.AcknowledgeDestinationAlarm(context.Background(), "vault", "tester")
	if err != nil {
		t.Fatalf("verify ack: %v", err)
	}
	return len(losses)
}

// ackRefused checks that an acknowledgement changes nothing while vault has a
// loss no finished verify reported.
func (f *nativeContentFixture) ackRefused(t *testing.T) {
	t.Helper()
	if _, err := f.store.AcknowledgeDestinationAlarm(context.Background(), "vault", "tester"); !errors.Is(err, store.ErrUnreportedLoss) {
		t.Fatalf("verify ack = %v, want ErrUnreportedLoss", err)
	}
	f.wantAlarm(t, true)
}

func known(rep RemoteVerifyReport) int { return len(rep.Acknowledged) + len(rep.PacksAcknowledged) }

// freed is a packed destination holding the only copy of a.txt, in each way it
// can.
func freed(t *testing.T, threshold string, encrypted bool) *nativeContentFixture {
	t.Helper()
	f := setupNativeContentFixture(t, localContent, threshold)
	if encrypted {
		f.encrypt(t)
	}
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustInit(t)
	offloadFile(t, f.store, f.volumeID(t), f.src, "a.txt")
	return f
}

// TestAnAcknowledgedPackedLossRaisesNoMoreAlarms: after `verify ack`, further
// passes and syncs raise nothing, a pass still names the loss and is clean, and
// the lost copy counts nowhere.
func TestAnAcknowledgedPackedLossRaisesNoMoreAlarms(t *testing.T) {
	for name, threshold := range packedShapes {
		for layout, encrypted := range map[string]bool{"packed": false, "encrypted": true} {
			t.Run(layout+"/"+name, func(t *testing.T) {
				f := freed(t, threshold, encrypted)
				f.loseArtifacts(t)
				f.verifyLost(t, false)
				f.wantAlarm(t, true)
				if n := f.ack(t); n != 1 {
					t.Fatalf("acknowledged %d losses, want 1", n)
				}

				for range 2 {
					f.mustPush(t)
					rep := f.verifyLost(t, true)
					if known(rep) != 1 || rep.AlarmRaised || rep.Unchecked != 0 {
						t.Fatalf("verify = %+v, want the loss named and nothing else", rep)
					}
					f.wantAlarm(t, false)
				}

				for _, c := range f.vector(t) {
					if c.VerifyMethod != store.VerifyMethodPresenceSize {
						t.Errorf("evidence = %+v, want it demoted by the loss", c)
					}
				}
				holds, err := f.store.DestinationHoldsFreedFile(context.Background(), f.volumeID(t), "vault")
				if err != nil || holds {
					t.Errorf("destination holds a freed file = %t, %v; want none", holds, err)
				}
				if level := f.statusLevel(t); level != status.LevelOK {
					t.Errorf("status = %v, want green, as for a mirror", level)
				}
				f.write(t, "a.txt", "alpha")
				f.index(t)
				if n := f.eligible(t); n != 0 {
					t.Errorf("offload counts %d file(s) as safe on the lost copy, want none", n)
				}
			})
		}
	}
}

// TestAnAcknowledgedUnreadableCopyFailsNoPass: a lost copy that is there again
// but can't be read stays known.
func TestAnAcknowledgedUnreadableCopyFailsNoPass(t *testing.T) {
	f := freed(t, "1B", false)
	putBack := f.loseArtifacts(t)
	f.verifyLost(t, false)
	f.ack(t)
	putBack()
	unreadable(t, f.objectPath("alpha"))

	rep := f.verifyLost(t, true)

	if known(rep) != 1 {
		t.Errorf("verify = %+v, want the loss named", rep)
	}
	f.wantAlarm(t, false)
}

// twoLosable pushes a.txt and b.txt in two pushes and frees both, so that each
// can be lost alone. lose moves the artifact of one aside.
func twoLosable(t *testing.T, threshold string) (f *nativeContentFixture, lose func(name string) (putBack func())) {
	t.Helper()
	f, _ = pushed(t, threshold, map[string]string{"a.txt": "alpha"})
	f.write(t, "b.txt", "beta")
	f.index(t)
	f.mustPush(t)
	artifacts := map[string]string{}
	for _, name := range []string{"a.txt", "b.txt"} {
		row := f.row(t, name)
		offloadFile(t, f.store, f.volumeID(t), f.src, name)
		if threshold == "1B" {
			artifacts[name] = f.objectPath(map[string]string{"a.txt": "alpha", "b.txt": "beta"}[name])
			continue
		}
		member, err := f.store.GetPackMember(context.Background(), row.ContentID, "vault")
		if err != nil {
			t.Fatal(err)
		}
		pack, err := f.store.GetPack(context.Background(), member.PackID)
		if err != nil {
			t.Fatal(err)
		}
		artifacts[name] = f.atDestination(PacksDirName, hex.EncodeToString(pack.PackKey))
	}
	return f, func(name string) func() {
		aside := filepath.Join(t.TempDir(), "aside")
		if err := os.Rename(artifacts[name], aside); err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := os.Rename(aside, artifacts[name]); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestAnotherPackedLossRaisesTheAlarmAgain: an acknowledgement covers the
// losses a finished verify reported, and no other one.
func TestAnotherPackedLossRaisesTheAlarmAgain(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name+"/after the acknowledgement", func(t *testing.T) {
			f, lose := twoLosable(t, threshold)
			lose("a.txt")
			f.verifyLost(t, false)
			f.ack(t)

			lose("b.txt")
			if rep := f.verifyLost(t, false); !rep.AlarmRaised || known(rep) != 1 {
				t.Fatalf("verify = %+v, want the new loss raised and the old one known", rep)
			}
			if n := f.ack(t); n != 1 {
				t.Errorf("acknowledged %d losses, want the new one", n)
			}
		})
		t.Run(name+"/found by a sync before the acknowledgement", func(t *testing.T) {
			f, lose := twoLosable(t, threshold)
			lose("a.txt")
			f.verifyLost(t, false)

			lose("b.txt")
			f.mustPush(t)

			f.ackRefused(t)
			f.verifyLost(t, false)
			if n := f.ack(t); n != 2 {
				t.Errorf("acknowledged %d losses, want both", n)
			}
		})
		t.Run(name+"/found by nobody at the acknowledgement", func(t *testing.T) {
			f, lose := twoLosable(t, threshold)
			lose("a.txt")
			f.verifyLost(t, false)
			lose("b.txt")

			if n := f.ack(t); n != 1 {
				t.Fatalf("acknowledged %d losses, want the reported one", n)
			}
			f.wantAlarm(t, false)
			f.mustPush(t)
			f.wantAlarm(t, true)
		})
	}
}

// TestAnAcknowledgedCopyThatComesBackIsWatchedAgain: once a pass has seen the
// copy, losing it again is a new loss.
func TestAnAcknowledgedCopyThatComesBackIsWatchedAgain(t *testing.T) {
	finds := map[string]func(t *testing.T, f *nativeContentFixture){
		"a verify": func(t *testing.T, f *nativeContentFixture) { f.verifyLost(t, false) },
		"a sync":   func(t *testing.T, f *nativeContentFixture) { f.mustPush(t) },
	}
	for name, threshold := range packedShapes {
		for who, find := range finds {
			t.Run(name+"/lost again, found by "+who, func(t *testing.T) {
				f := freed(t, threshold, false)
				putBack := f.loseArtifacts(t)
				f.verifyLost(t, false)
				f.ack(t)
				putBack()
				if rep := f.verifyLost(t, true); known(rep) != 0 || rep.Verified+rep.PacksVerified != 1 {
					t.Fatalf("verify = %+v, want the copy verified again", rep)
				}
				if n := f.eligible(t); n != 0 {
					t.Fatalf("an offloaded file is counted: %d", n)
				}

				f.loseArtifacts(t)
				find(t, f)

				f.wantAlarm(t, true)
			})
		}
	}
}

// TestASlowVerifyStampsNoCopyThatWentAgain: a lost copy is back, a pass reads
// it, and before the pass stamps what it read the copy goes again and a sync
// sees that. The loss stands, so the content keeps no proof.
func TestASlowVerifyStampsNoCopyThatWentAgain(t *testing.T) {
	cases := map[string]struct{ acknowledged, cutShort bool }{
		"acknowledged, gone": {acknowledged: true}, "open, gone": {},
		"acknowledged, cut short": {acknowledged: true, cutShort: true},
	}
	for name, threshold := range packedShapes {
		for how, c := range cases {
			t.Run(name+"/"+how, func(t *testing.T) {
				f := freed(t, threshold, false)
				artifact := f.objectPath("alpha")
				if threshold != "1B" {
					artifact = f.atDestination(PacksDirName, f.packFiles(t)[0])
				}
				putBack := f.loseArtifacts(t)
				f.verifyLost(t, false)
				if c.acknowledged {
					f.ack(t)
				}
				putBack()

				rep, err := VerifyRemote(&atFirstRead{Context: context.Background(), during: func() {
					f.loseArtifacts(t)
					if c.cutShort {
						if err := os.WriteFile(artifact, []byte("x"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					f.mustPush(t)
				}}, f.store, f.pair.Destination)

				if err != nil || rep.Verified+rep.PacksVerified != 0 || rep.Clean() != c.acknowledged || (known(rep) == 1) != c.acknowledged {
					t.Fatalf("verify = %+v, %v; want the loss to stand", rep, err)
				}
				proofs, err := f.store.ContentProofKeysOn(context.Background(), "vault", []int64{f.row(t, "a.txt").ContentID})
				if err != nil || len(proofs) != 0 {
					t.Errorf("proofs = %v, %v; want none", proofs, err)
				}
				f.wantAlarm(t, !c.acknowledged)
			})
		}
	}
}

// TestAHeldOrKilledVerifyLeavesNoLossSilent: a pass records a new loss and is
// held, or dies, before it has said so. No acknowledgement of an older alarm
// covers it.
func TestAHeldOrKilledVerifyLeavesNoLossSilent(t *testing.T) {
	const large = "more than eight bytes"
	setup := func(t *testing.T) *nativeContentFixture {
		f, _ := pushed(t, "8B", map[string]string{"large.txt": large, "small.txt": "beta"})
		f.write(t, "other.txt", "gamma")
		f.index(t)
		f.mustPush(t)
		for _, name := range []string{"large.txt", "small.txt", "other.txt"} {
			offloadFile(t, f.store, f.volumeID(t), f.src, name)
		}
		return f
	}
	losePack := func(t *testing.T, f *nativeContentFixture) {
		t.Helper()
		if err := os.Remove(f.atDestination(PacksDirName, f.packFiles(t)[0])); err != nil {
			t.Fatal(err)
		}
	}
	loseObject := func(t *testing.T, f *nativeContentFixture) {
		t.Helper()
		if err := os.Remove(f.objectPath(large)); err != nil {
			t.Fatal(err)
		}
	}
	for name, older := range map[string]bool{"over an older alarm": true, "as the first": false} {
		t.Run("held "+name, func(t *testing.T) {
			f := setup(t)
			if older {
				losePack(t, f)
				f.verifyLost(t, false)
			}
			loseObject(t, f)
			held := false

			_, err := VerifyRemote(&atPackSweep{Context: context.Background(), during: func() {
				held = true
				f.wantAlarm(t, true)
				f.ackRefused(t)
				if _, err := f.store.AbortRunningRuns(context.Background(), "ended from outside"); err != nil {
					t.Fatal(err)
				}
				f.mustPush(t)
				f.ackRefused(t)
			}}, f.store, f.pair.Destination)

			if !held || !errors.Is(err, store.ErrAlreadyFinished) {
				t.Fatalf("held = %t, verify = %v; want a pass whose run had ended", held, err)
			}
			f.wantAlarm(t, true)
		})
		t.Run("killed "+name, func(t *testing.T) {
			f := setup(t)
			if older {
				losePack(t, f)
				f.verifyLost(t, false)
			}
			loseObject(t, f)
			ctx, kill := context.WithCancel(context.Background())
			defer kill()

			if _, err := VerifyRemote(&atPackSweep{Context: ctx, during: kill}, f.store, f.pair.Destination); err == nil {
				t.Fatal("verify survived")
			}

			f.wantAlarm(t, true)
			f.mustPush(t)
			f.ackRefused(t)
			f.verifyLost(t, false)
			want := 1
			if older {
				want = 2
			}
			if n := f.ack(t); n != want {
				t.Errorf("acknowledged %d losses, want %d", n, want)
			}
		})
	}
}

// TestASyncDuringAVerifyLeavesItsLossToThatVerify: a pass records a loss and
// then reads the packs for a long time, and syncs find the same loss meanwhile.
// The pass is the one that names it, so `verify ack` covers it.
func TestASyncDuringAVerifyLeavesItsLossToThatVerify(t *testing.T) {
	const large = "more than eight bytes"
	f, _ := pushed(t, "8B", map[string]string{"large.txt": large, "small.txt": "beta"})
	offloadFile(t, f.store, f.volumeID(t), f.src, "large.txt")
	if err := os.Remove(f.objectPath(large)); err != nil {
		t.Fatal(err)
	}
	synced := 0

	rep, err := VerifyRemote(&atPackSweep{Context: context.Background(), during: func() {
		for range 2 {
			f.mustPush(t)
			synced++
		}
	}}, f.store, f.pair.Destination)

	if err != nil || len(rep.Missing) != 1 || synced != 2 {
		t.Fatalf("verify = %+v, %v after %d syncs; want the object missing", rep, err, synced)
	}
	if n := f.ack(t); n != 1 {
		t.Errorf("acknowledged %d losses, want the one the pass named", n)
	}
}

// TestASyncAfterWithdrawnProofsRaisesTheAlarm: an installed snapshot has no
// verification left, and a copy gone then is raised all the same, while an
// acknowledged one stays so.
func TestASyncAfterWithdrawnProofsRaisesTheAlarm(t *testing.T) {
	ctx := context.Background()
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f, lose := twoLosable(t, threshold)
			lose("a.txt")
			f.verifyLost(t, false)
			f.ack(t)
			if err := f.store.WithdrawDestinationProof(ctx, "vault"); err != nil {
				t.Fatal(err)
			}
			f.mustPush(t)
			f.wantAlarm(t, false)

			lose("b.txt")
			rep := f.mustPush(t)

			f.wantAlarm(t, true)
			if !warned(rep, "lost its copy of 1 content(s)") || !warned(rep, "b.txt") {
				t.Errorf("warnings = %q, want the new loss alone", rep.Warnings)
			}
		})
	}
}

// TestALostCopyWithoutAFingerprintComesBack: on a server that hashes nothing, a
// lost file that is there again at its recorded size is back, so that losing it
// once more is a new loss. At another size it is changed.
func TestALostCopyWithoutAFingerprintComesBack(t *testing.T) {
	for name, threshold := range packedShapes {
		t.Run(name, func(t *testing.T) {
			f := setupNativeContentFixture(t, sftpContentNoPrograms, threshold)
			f.write(t, "a.txt", "alpha")
			f.index(t)
			f.mustPush(t)
			offloadFile(t, f.store, f.volumeID(t), f.src, "a.txt")
			putBack := f.loseArtifacts(t)
			f.verifyLost(t, false)
			f.ack(t)
			putBack()

			if rep := f.verifyLost(t, true); known(rep) != 0 || rep.Pending+rep.PacksPending != 1 {
				t.Fatalf("verify = %+v, want the file back and pending", rep)
			}
			f.loseArtifacts(t)
			if rep := f.verifyLost(t, false); !rep.AlarmRaised {
				t.Fatalf("verify = %+v, want the new loss raised", rep)
			}
		})
	}
	t.Run("at another size", func(t *testing.T) {
		f := setupNativeContentFixture(t, sftpContentNoPrograms, "1B")
		f.write(t, "a.txt", "alpha")
		f.index(t)
		f.mustPush(t)
		offloadFile(t, f.store, f.volumeID(t), f.src, "a.txt")
		if err := os.Chmod(f.objectPath("alpha"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.objectPath("alpha"), []byte("alp"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.mustPush(t)
		f.ackRefused(t)

		rep := f.verifyLost(t, false)

		if len(rep.Mismatched) != 1 || rep.Mismatched[0].Algo != "size" {
			t.Errorf("verify = %+v, want the size named", rep)
		}
		f.ack(t)
	})
}

// TestALossNoPassCanRecheckCanBeAcknowledged: a sync finds a file gone, and it
// is back before a pass that can't hash it. The pass reports the loss once, so
// that `verify ack` can end the alarm.
func TestALossNoPassCanRecheckCanBeAcknowledged(t *testing.T) {
	f := setupNativeContentFixture(t, sftpContent, "1B")
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	offloadFile(t, f.store, f.volumeID(t), f.src, "a.txt")
	putBack := f.loseArtifacts(t)
	f.mustPush(t)
	putBack()
	f.pair.Destination.HashAlgo = "sha1"

	if rep := f.verifyLost(t, false); len(rep.Mismatched) != 1 || rep.Mismatched[0].Algo != "" {
		t.Errorf("verify = %+v, want the loss reported as unconfirmed", rep)
	}

	if rep := f.verifyLost(t, true); rep.Unchecked != 1 || rep.AlarmKept == "" {
		t.Errorf("verify = %+v, want the reported loss unchecked and the alarm kept", rep)
	}
	f.ack(t)
	if rep := f.verifyLost(t, true); known(rep) != 1 || rep.Unchecked != 0 {
		t.Errorf("verify = %+v, want the loss known", rep)
	}
}
