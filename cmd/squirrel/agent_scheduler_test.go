package main

import (
	"errors"
	"testing"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// TestVerifyRunStatus maps VerifyRemote outcomes to the status the scheduler
// logs, including the empty-string "nothing recorded" signal.
func TestVerifyRunStatus(t *testing.T) {
	cases := []struct {
		name string
		rep  sync.RemoteVerifyReport
		err  error
		want string
	}{
		{"error", sync.RemoteVerifyReport{RunID: 1}, errors.New("boom"), store.RunStatusFailed},
		{"no-op", sync.RemoteVerifyReport{RunID: 0}, nil, ""},
		{"clean", sync.RemoteVerifyReport{RunID: 2, Objects: 3, Verified: 3}, nil, store.RunStatusSuccess},
		{"mismatch", sync.RemoteVerifyReport{RunID: 3, Objects: 3, Missing: []string{"abcd"}}, nil, store.RunStatusPartial},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := verifyRunStatus(c.rep, c.err); got != c.want {
				t.Fatalf("verifyRunStatus = %q, want %q", got, c.want)
			}
		})
	}
}

// TestDurabilityPullStatus: a clean pull is success, a refused rewind is
// partial (surfaced, never applied), a transport error is failed.
func TestDurabilityPullStatus(t *testing.T) {
	if got, _ := durabilityPullStatus(sync.DurabilityPullReport{Applied: 2}, nil); got != store.RunStatusSuccess {
		t.Fatalf("clean pull status = %q, want success", got)
	}
	if got, msg := durabilityPullStatus(sync.DurabilityPullReport{Rewinds: []sync.DurabilityRewind{{}}}, nil); got != store.RunStatusPartial || msg == "" {
		t.Fatalf("rewind pull = (%q,%q), want partial with a message", got, msg)
	}
	if got, msg := durabilityPullStatus(sync.DurabilityPullReport{}, errors.New("timeout")); got != store.RunStatusFailed || msg != "timeout" {
		t.Fatalf("errored pull = (%q,%q), want (failed,timeout)", got, msg)
	}
}
