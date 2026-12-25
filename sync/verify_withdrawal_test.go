package sync

import (
	"context"
	"errors"
	"testing"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// verifyAcrossWithdrawal checks dest, which stands in alarm, and while the
// check reads a stored copy does what a refused sync does: it withdraws that
// copy's proof and demotes the volume's evidence. The alarm is acknowledged
// once the check has ended.
func verifyAcrossWithdrawal(t *testing.T, s *store.Store, dest *config.Destination, withdraw func(context.Context) error) {
	t.Helper()
	ctx := context.Background()
	volume, err := s.GetVolumeByName(ctx, "pics")
	if err != nil {
		t.Fatal(err)
	}
	runID, err := s.BeginRemoteVerifyRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RaiseDestinationAlarm(ctx, dest.Name, store.AlarmKindVerifyMismatch, "earlier finding", runID); err != nil {
		t.Fatal(err)
	}
	during := &midReadContext{Context: ctx, during: func() {
		if err := errors.Join(withdraw(ctx), s.DemoteFingerprintVerifiedVector(ctx, volume.ID, dest.Name)); err != nil {
			t.Error(err)
		}
	}}
	rep, err := VerifyRemote(during, s, dest)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if rep.Unchecked != 1 || !rep.Clean() || rep.AlarmKept == "" || rep.AlarmCleared {
		t.Errorf("report = %+v, want one unchecked, nothing found and the alarm kept", rep)
	}
	for _, c := range volumeComponents(t, s, "pics", dest.Name) {
		if c.VerifyMethod != store.VerifyMethodPresenceSize {
			t.Errorf("evidence = %+v, want it to stay demoted", c)
		}
	}
	if _, err := s.ClearDestinationAlarm(ctx, dest.Name, runID, "tester"); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyLeavesAWithdrawnPackedProofWithdrawn(t *testing.T) {
	ctx := context.Background()
	for _, shape := range pendingShapes {
		t.Run(shape.name, func(t *testing.T) {
			f := setupNativeContentFixture(t, localContent, "8B")
			f.write(t, "a.txt", shape.first)
			f.index(t)
			f.mustPush(t)
			objects, err := f.store.ListRemoteObjects(ctx, "vault")
			if err != nil {
				t.Fatal(err)
			}
			packs, err := f.store.ListRemotePacks(ctx, "vault")
			if err != nil {
				t.Fatal(err)
			}
			verifyAcrossWithdrawal(t, f.store, f.pair.Destination, func(ctx context.Context) error {
				if len(objects) == 1 {
					return f.store.WithdrawRemoteObjectVerification(ctx, objects[0].ContentID, "vault")
				}
				return f.store.WithdrawRemotePackVerification(ctx, packs[0].PackID, "vault")
			})
			if n := f.eligible(t); n != 0 {
				t.Errorf("%d file(s) are safe after the check, want 0", n)
			}
			offloadKeeps(t, f.store, f.src, "a.txt", f.pair.Destination)
		})
	}
}

func TestVerifyLeavesAWithdrawnMirrorProofWithdrawn(t *testing.T) {
	ctx := context.Background()
	f := setupMirrorFixture(t)
	f.write(t, "a.txt", "alpha")
	f.index(t)
	f.mustPush(t)
	copies, err := f.store.ListStoredRemotePaths(ctx, "usb")
	if err != nil || len(copies) != 1 || !copies[0].Verified {
		t.Fatalf("copies = %+v, %v; want one with a proof", copies, err)
	}
	verifyAcrossWithdrawal(t, f.store, f.pair.Destination, func(ctx context.Context) error {
		return f.store.WithdrawRemotePathVerification(ctx, copies[0].ID)
	})
	after, err := f.store.ListStoredRemotePaths(ctx, "usb")
	if err != nil || len(after) != 1 || after[0].Verified {
		t.Errorf("copies = %+v, %v; want one without a proof", after, err)
	}
	offloadKeeps(t, f.store, f.src, "a.txt", f.pair.Destination)
}
