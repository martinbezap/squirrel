package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/index"
	"github.com/mbertschler/squirrel/keys"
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
		{"looked for lost copies only", sync.RemoteVerifyReport{RunID: 4, PathsLost: 1}, nil, ""},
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

// A key file saved into a synced folder while the agent runs stops the next
// scheduled sync of that volume, which records a refused run.
func TestScheduledSyncRefusesAKeyFileThatAppears(t *testing.T) {
	root := t.TempDir()
	home, dst := filepath.Join(root, "home"), filepath.Join(root, "usb")
	for _, dir := range []string{filepath.Join(home, "squirrel"), dst} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, "squirrel", "config.toml")
	body := "[destinations.usb]\ntype = \"local\"\nformat = \"mirror\"\nroot = " + strconv.Quote(dst) +
		"\n[volumes.home]\npath = " + strconv.Quote(home) + "\nsync_to = [\"usb\"]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	kick := buildSchedulerSyncRunner(config.NewLive(cfg), s)

	key, err := keys.AddKey(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "squirrel", "key.txt"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Index(context.Background(), s, home, index.Options{Name: "home"}); err != nil {
		t.Fatal(err)
	}
	rep := kick(context.Background(), cfg.Volumes["home"], "usb")
	if !errors.Is(rep.Err, sync.ErrRefused) || rep.Status != store.RunStatusRefused {
		t.Fatalf("scheduled sync = status=%q err=%v, want a refusal", rep.Status, rep.Err)
	}
	if run, err := s.GetRun(context.Background(), rep.RunID); err != nil || run.Status != store.RunStatusRefused {
		t.Fatalf("run %d = %+v, %v; want it recorded as refused", rep.RunID, run, err)
	}
	if held, err := os.ReadDir(dst); err != nil || len(held) != 0 {
		t.Fatalf("the destination holds %v, %v", held, err)
	}
}

// A scheduled sync that fails before it reaches sync.RunPair, here because no
// kopia program is installed, records a refused run.
func TestScheduledSyncRecordsARefusalWithoutKopia(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.toml")
	body := "[destinations.vault]\ntype = \"kopia\"\nroot = " + strconv.Quote(filepath.Join(root, "repo")) +
		"\npassword = \"throwaway\"\n[volumes.home]\npath = " + strconv.Quote(home) + "\nsync_to = [\"vault\"]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := index.Index(context.Background(), s, home, index.Options{Name: "home"}); err != nil {
		t.Fatal(err)
	}

	rep := buildSchedulerSyncRunner(config.NewLive(cfg), s)(context.Background(), cfg.Volumes["home"], "vault")

	if rep.Err == nil || rep.Status != store.RunStatusRefused {
		t.Fatalf("scheduled sync = status=%q err=%v, want a refusal", rep.Status, rep.Err)
	}
	run, err := s.GetRun(context.Background(), rep.RunID)
	if err != nil || run.Status != store.RunStatusRefused || run.Destination.String != "vault" {
		t.Fatalf("run %d = %+v, %v; want it recorded as refused for vault", rep.RunID, run, err)
	}
}
