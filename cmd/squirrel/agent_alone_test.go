package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mbertschler/squirrel/store"
)

// TestCLISecondAgentRefusesAndChangesNothing: beside a running agent another
// one exits, with or without a port, and leaves even a dead run as it is.
func TestCLISecondAgentRefusesAndChangesNothing(t *testing.T) {
	for name, listen := range map[string]string{"with a port": "listen = \"127.0.0.1:0\"\n[agent.auth]\ntoken = \"t\"\n", "without one": ""} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "index.db")
			cfgPath := filepath.Join(dir, "config.toml")
			body := fmt.Sprintf("db = %q\n\n[agent]\n%s\n[volumes.photos]\npath = %q\nindex_every = \"1h\"\n", dbPath, listen, t.TempDir())
			if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			runCLI(t, "--config", cfgPath, "index", "photos")
			dead := beginRunningRun(t, dbPath, "photos")
			running, err := store.LockAgent(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = running.Close() }()

			ctx, cancel := context.WithTimeout(context.Background(), 0)
			defer cancel()
			isolateConfig(t)
			root := newRootCmd()
			root.SetArgs([]string{"--config", cfgPath, "agent"})
			root.SetOut(&syncBuf{})
			root.SetErr(&syncBuf{})
			if err := root.ExecuteContext(ctx); !errors.Is(err, store.ErrAgentRunning) {
				t.Fatalf("second agent = %v, want %v", err, store.ErrAgentRunning)
			}
			if got := getRun(t, dbPath, dead); got.Status != store.RunStatusRunning {
				t.Errorf("run %d = %s after the refused agent, want it left as it was", dead, got.Status)
			}
		})
	}
}
