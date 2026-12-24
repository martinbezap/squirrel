package store

import (
	"context"
	"testing"
)

// A check that loses a key leaves what this node advanced by fingerprint on an
// encrypted destination at presence+size; other destinations keep theirs.
func TestAKitCheckThatLosesAKeyDemotesTheVector(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	volumeID := makeVolume(t, s, "/v")
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		t.Fatalf("GetSelfNode: %v", err)
	}
	method := func(destination string) string {
		t.Helper()
		components, err := s.ListDestinationRunIDs(ctx, volumeID, destination)
		if err != nil || len(components) != 1 {
			t.Fatalf("components of %s = %v, %v", destination, components, err)
		}
		return components[0].VerifyMethod
	}
	for _, destination := range []string{"vault", "plain"} {
		if err := s.UpsertDestinationRunIDVerified(ctx, volumeID, destination, self.ID, 1, VerifyMethodFingerprint, false); err != nil {
			t.Fatalf("UpsertDestinationRunIDVerified: %v", err)
		}
	}

	for _, step := range []struct {
		keys []string
		want string
	}{
		{[]string{"aa"}, VerifyMethodFingerprint},
		{[]string{"aa", "bb"}, VerifyMethodFingerprint},
		{[]string{"bb"}, VerifyMethodPresenceSize},
	} {
		if _, err := s.RecordKitCheck(ctx, step.keys, "vault"); err != nil {
			t.Fatalf("RecordKitCheck(%v): %v", step.keys, err)
		}
		if got := method("vault"); got != step.want {
			t.Fatalf("after %v: vault = %q, want %q", step.keys, got, step.want)
		}
		if got := method("plain"); got != VerifyMethodFingerprint {
			t.Fatalf("after %v: plain = %q", step.keys, got)
		}
	}
}
