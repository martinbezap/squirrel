package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCLITombstoneForTheOnlyCopyAMirrorLost(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other", "c.txt": "third"})
	m.offload(t)
	m.loseCopy(t)
	out, _ := runCLIExpectErr(t, "--config", m.config, "status")
	wantContains(t, out, "1 offloaded file has no proven copy (a.txt): `squirrel tombstone pics` lists it and says what to do. It changes nothing.")
	wantContains(t, m.run(t, "tombstone", "pics"), "1 offloaded file of pics has no proven copy:\n  a.txt  5 B  lost at usb\n",
		"such as `squirrel tombstone pics a.txt`. This deletes nothing.",
		"After a recovery, run `squirrel sync` and `squirrel verify` first: a file counts as safe again once a disk is checked, or once a sync to the machine that holds it ran.")

	wantContains(t, m.run(t, "tombstone", "pics", "a.txt"), "1 offloaded file of pics has a tombstone now:\n  a.txt  5 B\n"+
		"usb is no longer in alarm: every file it lost has a tombstone.\n")

	m.wantGreen(t)
	wantContains(t, m.run(t, "tombstone", "pics"), "1 offloaded file of pics is gone forever, which you accepted:\n  a.txt  5 B  tombstone of ")
	m.run(t, "verify", "usb")
	m.wantGreen(t)

	if out := m.run(t, "offload", "pics", "b.txt"); !strings.Contains(out, "offloaded=1 ") {
		t.Fatalf("offload:\n%s", out)
	}
	if err := os.Remove(filepath.Join(m.mirror, "pics", "b.txt")); err != nil {
		t.Fatal(err)
	}
	_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")
	m.wantRed(t)
	wantContains(t, m.run(t, "tombstone", "pics", "b.txt"), "usb is no longer in alarm: every file it lost has a tombstone.\n")
	m.wantGreen(t)
}

func TestCLITombstoneForTheOnlyCopiesAPackedDestinationLost(t *testing.T) {
	m, _ := freedMachine(t, packedShapes[1])
	config := []string{"--config", m.cfgPath}
	squirrel := func(args ...string) string { return runCLI(t, append(config, args...)...) }
	m.loseObjectsAndPacks(t)
	writeTestFile(t, filepath.Join(m.path("docs"), "c.txt"), "docs gamma")
	m.indexAndSync(t)
	_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
	out, _ := runCLIExpectErr(t, append(config, "status")...)
	wantContains(t, out, "2 offloaded files have no proven copy (first a.txt)")

	wantContains(t, squirrel("tombstone", "docs", "."), "2 offloaded files of docs have a tombstone now:",
		"backup is no longer in alarm: every file it lost has a tombstone.")
	squirrel("verify", "backup")

	wantContains(t, squirrel("status"), "2 offloaded files are gone forever, which you accepted", "overall: green")
	wantContains(t, squirrel("tombstone", "docs"), "  a.txt  ", "  sub/b.txt  ")
}

// A loss on a drive says nothing about the copy a machine was given later: once
// that machine leaves the config, only a tombstone accepts the loss.
func TestCLIStatusAmberAfterTheLaterHolderOfALostFileLeft(t *testing.T) {
	f := newHubFixture(t)
	freeFromHubAfterALossOnADrive(t, f)

	requireContains(t, f.fails("status"), "1 offloaded file has no proven copy (a.txt)", "overall: amber")
	out := f.run("tombstone", "pics")
	requireContains(t, out, "a.txt  16 B  lost at usb (not in the config)")
	requireLacks(t, out, "which you accepted")
}

// freeFromHubAfterALossOnADrive loses a drive's copy of a.txt and ends the
// alarm, retires the drive, frees the file at nas and takes nas out of the
// config.
func freeFromHubAfterALossOnADrive(t *testing.T, f *hubFixture) {
	t.Helper()
	withHub := string(readTestFile(t, f.configPath))
	root := filepath.Join(t.TempDir(), "usb")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	drive := fmt.Sprintf("[destinations.usb]\ntype = \"local\"\nroot = %q\nlayout = \"mirror\"\n", root)
	writeTestFile(t, f.configPath, strings.Replace(withHub,
		"sync_to = [\"nas\"]\noffload_requires = [\"nas\"]\n", "sync_to = [\"usb\"]\n", 1)+drive)
	writeTestFile(t, filepath.Join(f.laptop, "a.txt"), "content of a.txt")
	f.run("index", "pics")
	f.run("sync", "pics", "--init")
	if err := os.Remove(filepath.Join(root, "pics", "a.txt")); err != nil {
		t.Fatal(err)
	}
	f.fails("verify", "usb")
	f.run("verify", "clear-alarm", "usb")

	writeTestFile(t, f.configPath, withHub)
	f.run("sync", "pics")
	f.run("offload", "pics", "a.txt")
	writeTestFile(t, f.configPath, withoutNas(withHub))
}

// withoutNas is a hubFixture config as it reads once nas has left it.
func withoutNas(config string) string {
	config, _, _ = strings.Cut(config, "[nodes.nas]")
	return strings.Replace(config, "sync_to = [\"nas\"]\noffload_requires = [\"nas\"]\n", "", 1)
}

// withoutDestination is a config as it reads once its volumes and the
// destination have parted.
func withoutDestination(t *testing.T, configPath, name string) {
	t.Helper()
	config := string(readTestFile(t, configPath))
	before, table, _ := strings.Cut(config, "[destinations."+name+"]")
	_, volumes, found := strings.Cut(table, "[volumes.")
	if !found {
		t.Fatalf("no volume after destination %q:\n%s", name, config)
	}
	quoted := fmt.Sprintf("[%q]\n", name)
	config = strings.NewReplacer("sync_to = "+quoted, "", "offload_requires = "+quoted, "").Replace(before + "[volumes." + volumes)
	writeTestFile(t, configPath, config)
}

func TestCLITombstoneAfterTheDestinationForgotTheFile(t *testing.T) {
	for name, forget := range map[string]func(t *testing.T, m lostMachine){
		"reset": func(t *testing.T, m lostMachine) {
			out := runCLI(t, "--config", m.cfgPath, "destination", "reset", "backup", "--yes", "--forget-offloaded")
			wantContains(t, out, "To accept that these files are gone forever: `squirrel tombstone docs`\n")
			m.indexAndSync(t, "--init")
			wantContains(t, runCLI(t, "--config", m.cfgPath, "tombstone", "docs"), "no destination has a record of it")
		},
		"left the config": func(t *testing.T, m lostMachine) { withoutDestination(t, m.cfgPath, "backup") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, "layout = \"packed\"\nencrypted = false\n", "docs")
			m.indexAndSync(t, "--init")
			runCLI(t, "--config", m.cfgPath, "offload", "docs", "a.txt")
			forget(t, m)
			out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "status")
			wantContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")

			runCLI(t, "--config", m.cfgPath, "tombstone", "docs", "a.txt")

			wantContains(t, runCLI(t, "--config", m.cfgPath, "status"), "1 offloaded file is gone forever", "overall: green")
		})
	}
}

// A file whose last good check still counts is safe: naming it changes nothing,
// and one wrong path keeps every other file from getting a tombstone.
func TestCLITombstoneRefusesAPathWithoutALostFile(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.run(t, "offload", "pics", ".")
	refused := func(named ...string) {
		t.Helper()
		_, err := runCLIExpectErr(t, append([]string{"--config", m.config, "tombstone", "pics"}, named...)...)
		want := "no offloaded file without a proven copy is at " + named[len(named)-1] + ", so nothing was changed"
		if err.Error() != want {
			t.Errorf("tombstone %v = %q, want %q", named, err, want)
		}
	}
	if err := os.Rename(m.mirror, m.mirror+"-unplugged"); err != nil {
		t.Fatal(err)
	}
	_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")
	out, _ := runCLIExpectErr(t, "--config", m.config, "status")
	wantContains(t, out, "make sure that it is connected and readable, and run `squirrel verify usb`. If it is broken for good, `squirrel destination reset usb --dry-run` lists what would be given up.")
	wantContains(t, m.run(t, "tombstone", "pics"), "No offloaded file of pics is without a proven copy.")
	refused("a.txt")

	if err := os.Rename(m.mirror+"-unplugged", m.mirror); err != nil {
		t.Fatal(err)
	}
	m.loseCopy(t)
	refused("b.txt")
	refused("a.txt", "b.txt")
	refused("a.txt", "c.txt")
	requireLacks(t, m.run(t, "tombstone", "pics"), "which you accepted")
}

func TestCLITombstoneStopsCountingOnceTheCopyCameBack(t *testing.T) {
	for name, after := range map[string]func(t *testing.T, m mirrorCLI, move func()){
		"and was lost again": func(t *testing.T, m mirrorCLI, moveAside func()) {
			moveAside()
			_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")
		},
		"and the destination left the config": func(t *testing.T, m mirrorCLI, _ func()) {
			withoutDestination(t, m.config, "usb")
		},
		"was lost again and the destination was reset": func(t *testing.T, m mirrorCLI, moveAside func()) {
			moveAside()
			_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")
			m.run(t, "destination", "reset", "usb", "--yes", "--forget-offloaded")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
			m.offload(t)
			stored, aside := filepath.Join(m.mirror, "pics", "a.txt"), filepath.Join(t.TempDir(), "a.txt")
			move := func(from, to string) {
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
			}
			move(stored, aside)
			_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")
			m.run(t, "tombstone", "pics", "a.txt")
			move(aside, stored)
			m.run(t, "verify", "usb")

			after(t, m, func() { move(stored, aside) })

			out, _ := runCLIExpectErr(t, "--config", m.config, "status")
			wantContains(t, out, "1 offloaded file has no proven copy (a.txt)")
			requireLacks(t, out, "which you accepted")
		})
	}
}

// tombstonedWhileAway offloads a.txt, takes the destination out of the config
// and gives the file a tombstone. The two big files are what a mirror check
// re-reads next, so that it leaves the copy of a.txt unread.
func tombstonedWhileAway(t *testing.T, layout string) (m lostMachine, back, away func()) {
	t.Helper()
	m = newMachine(t, "layout = \""+layout+"\"\nencrypted = false\n", "docs")
	m.indexAndSync(t, "--init")
	for i, name := range []string{"big1.bin", "big2.bin"} {
		writeTestFile(t, filepath.Join(m.path("docs"), name), incompressible(byte(i)))
	}
	m.indexAndSync(t)
	runCLI(t, "--config", m.cfgPath, "verify", "backup")
	runCLI(t, "--config", m.cfgPath, "offload", "docs", "a.txt")
	config := string(readTestFile(t, m.cfgPath))
	back = func() { writeTestFile(t, m.cfgPath, config) }
	away = func() { withoutDestination(t, m.cfgPath, "backup") }
	away()
	runCLI(t, "--config", m.cfgPath, "tombstone", "docs", "a.txt")
	return m, back, away
}

// incompressible is 1 MiB that stays that size in a compressed pack.
func incompressible(seed byte) string {
	b := make([]byte, 1<<20)
	_, _ = rand.NewChaCha8([32]byte{seed}).Read(b)
	return string(b)
}

// A destination that comes back and passes a check holds the file again, so the
// file needs a new tombstone once it is gone again.
func TestCLITombstoneEndsAtACleanVerify(t *testing.T) {
	for layout, checked := range map[string]string{"mirror": " reread=1 ", "packed": " missing=0 "} {
		t.Run(layout, func(t *testing.T) {
			m, back, away := tombstonedWhileAway(t, layout)
			back()
			wantContains(t, runCLI(t, "--config", m.cfgPath, "verify", "backup"), checked)
			away()
			out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "status")
			wantContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")
			requireLacks(t, out, "which you accepted")
		})
	}
}

// A check of an unplugged disk ends no tombstone.
func TestCLITombstoneStaysAfterAFailedVerify(t *testing.T) {
	for _, layout := range []string{"mirror", "packed"} {
		t.Run(layout, func(t *testing.T) {
			m, back, away := tombstonedWhileAway(t, layout)
			back()
			if err := os.Rename(m.dest, m.dest+"-unplugged"); err != nil {
				t.Fatal(err)
			}
			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")
			if err := os.Rename(m.dest+"-unplugged", m.dest); err != nil {
				t.Fatal(err)
			}
			away()
			wantContains(t, runCLI(t, "--config", m.cfgPath, "status"), "1 offloaded file is gone forever, which you accepted")
		})
	}
}

// A check that fails on stored files it can't read still ends the tombstone of a
// file it has proof of.
func TestCLITombstoneEndsAtAVerifyThatCannotReadOtherFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	for _, layout := range []string{"mirror", "packed"} {
		t.Run(layout, func(t *testing.T) {
			m, back, away := tombstonedWhileAway(t, layout)
			makeBigFilesUnreadable(t, m.dest)
			back()
			out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")
			wantContains(t, out, "could not be read")
			away()
			out, _ = runCLIExpectErr(t, "--config", m.cfgPath, "status")
			wantContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")
			requireLacks(t, out, "which you accepted")
		})
	}
}

// A verify that is stopped has recorded what it proved and ended no tombstone.
// The next one ends them, also when it finds the copies lost again.
func TestCLITombstoneEndsAtTheVerifyAfterAnInterruptedOne(t *testing.T) {
	for layout, lose := range map[string]func(*testing.T, lostMachine){
		"mirror": func(t *testing.T, m lostMachine) {
			if err := os.Remove(filepath.Join(m.dest, "docs", "a.txt")); err != nil {
				t.Fatal(err)
			}
		},
		"packed": func(t *testing.T, m lostMachine) { m.loseObjectsAndPacks(t) },
	} {
		t.Run(layout, func(t *testing.T) {
			m, back, _ := tombstonedWhileAway(t, layout)
			back()
			runCLI(t, "--config", m.cfgPath, "verify", "backup")
			reopenTombstones(t, filepath.Join(m.home, "index.db"))
			lose(t, m)

			_, _ = runCLIExpectErr(t, "--config", m.cfgPath, "verify", "backup")
			runCLI(t, "--config", m.cfgPath, "verify", "clear-alarm", "backup")

			out, _ := runCLIExpectErr(t, "--config", m.cfgPath, "status")
			wantContains(t, out, "1 offloaded file has no proven copy (a.txt)")
			requireLacks(t, out, "which you accepted")
		})
	}
}

// reopenTombstones leaves the index as a verify does that is stopped before it
// ends the tombstones of what it proved.
func reopenTombstones(t *testing.T, index string) {
	t.Helper()
	db, err := sql.Open("sqlite", index)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec(`UPDATE tombstones SET ended_run_id = NULL WHERE ended_run_id IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("the verify had ended %d tombstones (err=%v), want 1", n, err)
	}
}

// makeBigFilesUnreadable takes the read permission from what stores the two big
// files of tombstonedWhileAway.
func makeBigFilesUnreadable(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil || info.Size() < 1<<19 {
			return err
		}
		return os.Chmod(path, 0)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A sync that puts the content on the destination again ends the tombstone, so
// losing that copy takes a new one.
func TestCLITombstoneEndsAtASyncThatUploadsTheContent(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)
	m.run(t, "tombstone", "pics", "a.txt")
	again := filepath.Join(m.volume, "again.txt")
	writeTestFile(t, again, "hello")
	m.run(t, "index", "pics")
	m.run(t, "sync", "pics")

	for _, path := range []string{again, filepath.Join(m.mirror, "pics", "again.txt")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	m.run(t, "index", "pics")
	_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")

	out, _ := runCLIExpectErr(t, "--config", m.config, "status")
	wantContains(t, out, "1 offloaded file has no proven copy (a.txt)")
	requireLacks(t, out, "which you accepted")
}

// A loss that a sync finds before a verify does takes one tombstone.
func TestCLITombstoneStandsWhenVerifyFindsTheLossThatSyncFound(t *testing.T) {
	m, _ := freedMachine(t, packedShapes[1])
	config := []string{"--config", m.cfgPath}
	squirrel := func(args ...string) string { return runCLI(t, append(config, args...)...) }
	m.loseObjectsAndPacks(t)
	writeTestFile(t, filepath.Join(m.path("docs"), "c.txt"), "docs gamma")
	m.indexAndSync(t)

	wantContains(t, squirrel("tombstone", "docs", "."), "2 offloaded files of docs have a tombstone now:", "backup is still in alarm")
	_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
	squirrel("verify", "clear-alarm", "backup")
	squirrel("verify", "backup")

	wantContains(t, squirrel("status"), "2 offloaded files are gone forever, which you accepted", "overall: green")
}

// A loss that a sync found is one that clear-alarm refuses until a verify has
// named it, so the hint names that verify first: after a full verify, and with
// none yet.
func TestCLITombstoneNamesTheVerifyBeforeClearAlarm(t *testing.T) {
	for name, verified := range map[string]bool{"after a full verify": true, "with no verify yet": false} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t, packedShapes[0].settings, "docs")
			m.growToObjects(t)
			m.indexAndSync(t, "--init")
			config := []string{"--config", m.cfgPath}
			squirrel := func(args ...string) string { return runCLI(t, append(config, args...)...) }
			content := readTestFile(t, filepath.Join(m.path("docs"), "a.txt"))
			squirrel("offload", "docs", "a.txt")
			if verified {
				squirrel("verify", "backup")
			}
			objects, err := filepath.Glob(filepath.Join(m.dest, "objects", "*"))
			if err != nil {
				t.Fatal(err)
			}
			for _, object := range objects {
				if bytes.Equal(readTestFile(t, object), content) {
					if err := os.Remove(object); err != nil {
						t.Fatal(err)
					}
				}
			}
			m.indexAndSync(t)

			wantContains(t, squirrel("tombstone", "docs", "a.txt"), "backup is still in alarm. To end the alarm: "+
				"`squirrel verify backup`, then `squirrel verify clear-alarm backup`\n")
			_, err = runCLIExpectErr(t, append(config, "verify", "clear-alarm", "backup")...)
			wantContains(t, err.Error(), "lost more since the last finished verify")
			_, _ = runCLIExpectErr(t, append(config, "verify", "backup")...)
			squirrel("verify", "clear-alarm", "backup")
		})
	}
}

// A machine that holds the file again ends its tombstone, so the file needs a
// new one once the machine has left the config.
func TestCLITombstoneEndsOnceAMachineHoldsTheFileAgain(t *testing.T) {
	for name, tombstone := range map[string]func(t *testing.T, f *hubFixture, config string){
		"which it had lost": func(t *testing.T, f *hubFixture, _ string) {
			stored, aside := filepath.Join(f.hubs, "a.txt"), filepath.Join(t.TempDir(), "a.txt")
			if err := os.Rename(stored, aside); err != nil {
				t.Fatal(err)
			}
			f.fails("verify", "nas")
			f.run("tombstone", "pics", "a.txt")
			if err := os.Rename(aside, stored); err != nil {
				t.Fatal(err)
			}
		},
		"with no loss on record": func(t *testing.T, f *hubFixture, config string) {
			writeTestFile(t, f.configPath, withoutNas(config))
			f.run("tombstone", "pics", "a.txt")
			writeTestFile(t, f.configPath, config)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHubFixture(t)
			f.free("a.txt")
			config := string(readTestFile(t, f.configPath))
			tombstone(t, f, config)
			requireContains(t, f.run("verify", "nas"), "held=1 lost=0")

			writeTestFile(t, f.configPath, withoutNas(config))

			out := f.fails("status")
			requireContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")
			requireLacks(t, out, "which you accepted")
		})
	}
}

// The only copy lost stays named after its alarm ended, until it has a
// tombstone, and the next offload of the same file needs one of its own.
func TestCLITombstoneCountsForTheOffloadItWasPlacedFor(t *testing.T) {
	f := newHubFixture(t)
	dir := filepath.Dir(f.configPath)
	nasConfig := filepath.Join(dir, "nas.toml")
	writeTestFile(t, nasConfig, fmt.Sprintf("db = %q\nnode_name = \"nas\"\n[volumes.pics]\npath = %q\n",
		filepath.Join(dir, "nas.db"), f.hubs))
	loseAndEndTheAlarm := func() {
		f.free("a.txt")
		f.hubRemoves("a.txt")
		runCLI(t, "--config", nasConfig, "index", "pics")
		f.fails("verify", "nas")
		f.run("verify", "clear-alarm", "nas")
		f.run("verify", "nas")
	}
	wantAmber := func() {
		t.Helper()
		out := f.fails("status")
		requireContains(t, out, "1 offloaded file has no proven copy (a.txt)", "overall: amber")
		requireLacks(t, out, "which you accepted")
	}

	loseAndEndTheAlarm()
	wantAmber()
	f.run("tombstone", "pics", "a.txt")
	wantGoneFile(t, f.run("status"))

	f.free("a.txt")
	config := string(readTestFile(t, f.configPath))
	writeTestFile(t, f.configPath, withoutNas(config))
	wantAmber()
	writeTestFile(t, f.configPath, config)

	loseAndEndTheAlarm()
	wantAmber()
	f.run("tombstone", "pics", ".")
	wantGoneFile(t, f.run("status"))
}

// A tombstone is about status alone: offload frees and refuses what it did
// before, and no file goes anywhere.
func TestCLITombstoneLeavesOffloadAndEveryFileAlone(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)
	plan := func() string { return m.run(t, "offload", "pics", ".", "--dry-run", "--per-file") }
	stored := func() (files []string) {
		for _, root := range []string{m.volume, m.mirror} {
			if err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
				files = append(files, path)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		return files
	}
	wantPlan, wantFiles := plan(), stored()

	m.run(t, "tombstone", "pics", "a.txt")

	if got := plan(); got != wantPlan {
		t.Errorf("offload plan changed:\n%s\nwas:\n%s", got, wantPlan)
	}
	if got := stored(); !slices.Equal(got, wantFiles) {
		t.Errorf("files = %v, want %v", got, wantFiles)
	}
	writeTestFile(t, filepath.Join(m.volume, "copy.txt"), "hello")
	m.run(t, "index", "pics")
	wantContains(t, plan(), "copy.txt", "not_durable=1")
}

func TestCLIDestinationResetLeavesOutATombstonedFile(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "b.txt": "other"})
	m.offload(t)
	m.loseCopy(t)
	reset := []string{"--config", m.config, "destination", "reset", "usb", "--yes"}
	if _, err := runCLIExpectErr(t, reset...); !strings.Contains(err.Error(), "it would forget 1 offloaded file(s)") {
		t.Fatalf("reset before the tombstone = %v", err)
	}

	m.run(t, "tombstone", "pics", "a.txt")

	requireLacks(t, runCLI(t, reset...), "may be on")
}
