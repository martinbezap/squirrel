package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mbertschler/squirrel/keys"
)

// packedShape is a way a packed destination holds a file.
type packedShape struct {
	name      string
	settings  string
	encrypted bool
	// objects says that the files are large enough to be objects of their own.
	objects bool
}

var packedShapes = []packedShape{
	{name: "packed object", settings: "layout = \"packed\"\nencrypted = false\n", objects: true},
	{name: "pack", settings: "layout = \"packed\"\nencrypted = false\n"},
	{name: "encrypted object", settings: "layout = \"packed\"\nencrypted = true\n", encrypted: true, objects: true},
	{name: "encrypted pack", settings: "layout = \"packed\"\nencrypted = true\n", encrypted: true},
}

// freedMachine is a machine whose volume docs is on backup alone, every file
// freed, and the index there knows it. kit is the recovery kit of an encrypted
// backup.
func freedMachine(t *testing.T, shape packedShape) (m lostMachine, kit string) {
	t.Helper()
	m = newMachine(t, shape.settings, "docs")
	if shape.objects {
		m.growToObjects(t)
	}
	if shape.encrypted {
		useFakeTerminal(t)
		kit = m.newKey(t)
	}
	m.indexAndSync(t, "--init")
	runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")
	if kept := m.onDisk(t); len(kept) != 0 {
		t.Fatalf("offload kept %v", kept)
	}
	m.indexAndSync(t)
	return m, kit
}

// loseObjectsAndPacks removes every object and pack on backup, leaving the
// placement maps.
func (m lostMachine) loseObjectsAndPacks(t *testing.T) {
	t.Helper()
	var lost int
	for _, dir := range []string{"objects", "packs"} {
		err := filepath.WalkDir(filepath.Join(m.dest, dir), func(path string, e fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil || e.IsDir() || strings.HasPrefix(e.Name(), "map-") {
				return err
			}
			lost++
			return os.Remove(path)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if lost == 0 {
		t.Fatal("backup held no object or pack")
	}
}

// TestSyncAfterRecoverOrRestoreRaisesTheAlarmForALostFreedFile: an index
// installed from a snapshot holds no verification, and a sync that finds a
// freed file gone raises the alarm all the same.
func TestSyncAfterRecoverOrRestoreRaisesTheAlarmForALostFreedFile(t *testing.T) {
	installs := map[string]func(t *testing.T, shape packedShape) (run func(args ...string) []string){
		"recover": func(t *testing.T, shape packedShape) func(...string) []string {
			m, kit := freedMachine(t, shape)
			m.lose(t)
			if shape.encrypted {
				if err := os.WriteFile(keys.Path(m.cfgPath), []byte(kit), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runCLI(t, m.recoverArgs()...)
			m.loseObjectsAndPacks(t)
			return m.args
		},
		"db restore": func(t *testing.T, shape packedShape) func(...string) []string {
			m, _ := freedMachine(t, shape)
			snapshot := filepath.Join(m.root, "snapshot.db")
			runCLI(t, "--config", m.cfgPath, "db", "backup", "--to", snapshot)
			runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot)
			m.loseObjectsAndPacks(t)
			return func(args ...string) []string { return append([]string{"--config", m.cfgPath}, args...) }
		},
	}
	for install, prepare := range installs {
		for _, shape := range packedShapes {
			t.Run(install+"/"+shape.name, func(t *testing.T) {
				args := prepare(t, shape)

				synced := runCLI(t, args("sync")...)

				wantContains(t, synced, "lost its copy of 2 content(s)", "the destination is now in alarm")
				isolateConfig(t)
				status, err := runAnyway(args("status"))
				if err == nil || !strings.Contains(status, " alarm ") {
					t.Errorf("status (%v):\n%s", err, status)
				}
			})
		}
	}
}

// TestVerifyAckNamesWhatItAcknowledged walks a lost freed file from the sync
// that finds it to the clean pass after `verify clear-alarm`.
func TestVerifyAckNamesWhatItAcknowledged(t *testing.T) {
	for _, shape := range []packedShape{packedShapes[0], packedShapes[3]} {
		t.Run(shape.name, func(t *testing.T) {
			m, _ := freedMachine(t, shape)
			config := []string{"--config", m.cfgPath}
			m.loseObjectsAndPacks(t)
			runCLI(t, append(config, "sync")...)

			_, err := runCLIExpectErr(t, append(config, "verify", "clear-alarm", "backup")...)
			wantContains(t, err.Error(), "lost more since the last finished verify, so its alarm was not cleared",
				"run `squirrel verify backup`, then `squirrel verify clear-alarm backup` again")

			_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
			acked := runCLI(t, append(config, "verify", "clear-alarm", "backup")...)
			kind := "object "
			if strings.HasSuffix(shape.name, "pack") {
				kind = "pack "
			}
			wantContains(t, acked, "backup: "+kind, " is lost there", "backup is no longer in alarm")

			again := runCLI(t, append(config, "verify", "backup")...)
			wantContains(t, again, "verify backup: "+kind, ": still lost, and its alarm was cleared earlier", " still_lost=")
			if strings.Contains(again, "error:") || strings.Contains(again, "ALARM") {
				t.Errorf("verify after the acknowledgement:\n%s", again)
			}
		})
	}
}

// TestAnOldSnapshotsReportLetsNoPackedLossBeAcknowledged: a snapshot holds a
// loss a verify reported, acknowledged or not, and is installed. The sync after
// it raises the alarm, and `verify clear-alarm` waits for a verify to report the loss
// again.
func TestAnOldSnapshotsReportLetsNoPackedLossBeAcknowledged(t *testing.T) {
	for name, acknowledged := range map[string]bool{"acknowledged": true, "open": false} {
		for _, shape := range []packedShape{packedShapes[0], packedShapes[1]} {
			t.Run(shape.name+"/"+name, func(t *testing.T) {
				m, _ := freedMachine(t, shape)
				config := []string{"--config", m.cfgPath}
				m.loseObjectsAndPacks(t)
				_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
				if acknowledged {
					runCLI(t, append(config, "verify", "clear-alarm", "backup")...)
				}
				snapshot := filepath.Join(m.root, "snapshot.db")
				runCLI(t, append(config, "db", "backup", "--to", snapshot)...)

				runCLI(t, append(config, "db", "restore", snapshot)...)
				synced := runCLI(t, append(config, "sync")...)
				if acknowledged {
					wantContains(t, synced, "the destination is now in alarm")
				}

				_, err := runCLIExpectErr(t, append(config, "verify", "clear-alarm", "backup")...)
				wantContains(t, err.Error(), "lost more since the last finished verify")
				_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
				wantContains(t, runCLI(t, append(config, "verify", "clear-alarm", "backup")...), " is lost there")
			})
		}
	}
}
