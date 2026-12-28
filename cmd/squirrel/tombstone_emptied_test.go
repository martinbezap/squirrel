package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/volmark"
)

// overdueSoon turns a place amber once a freed file has relied on it for a
// second without a check, the shortest time the config takes.
const overdueSoon = "\n[agent]\nverify_warn_after = \"1s\"\n"

// emptiedPlace is a destination or machine that held nothing but two offloaded
// files of volume, and lost both.
type emptiedPlace struct {
	name, config, db, volume, dir string
	files                         [2]string
	// held are the files at the place that hold the two.
	held    []string
	putBack func(t *testing.T)
	// loseNew takes away what a later sync brought of dir's new.txt.
	loseNew func(t *testing.T)
}

// setAside takes paths away and returns what puts them back, with the size and
// time they had.
func setAside(t *testing.T, paths ...string) (putBack func(t *testing.T)) {
	t.Helper()
	aside := t.TempDir()
	move := func(t *testing.T, back bool) {
		t.Helper()
		for i, path := range paths {
			from, to := path, filepath.Join(aside, strconv.Itoa(i))
			if back {
				from, to = to, from
			}
			if err := os.Rename(from, to); err != nil {
				t.Fatal(err)
			}
		}
	}
	move(t, false)
	return func(t *testing.T) { move(t, true) }
}

func emptiedMirror(t *testing.T) emptiedPlace {
	m := setupMirrorCLI(t, map[string]string{"one.txt": "first", "two.txt": "second"})
	m.run(t, "offload", "pics", "one.txt", "two.txt")
	held := []string{filepath.Join(m.mirror, "pics", "one.txt"), filepath.Join(m.mirror, "pics", "two.txt")}
	writeTestFile(t, m.config, string(readTestFile(t, m.config))+overdueSoon)
	return emptiedPlace{
		name: "usb", config: m.config, db: filepath.Join(filepath.Dir(m.config), "index.db"),
		volume: "pics", dir: m.volume, files: [2]string{"one.txt", "two.txt"},
		held: held, putBack: setAside(t, held...),
		loseNew: func(t *testing.T) { removeAll(t, filepath.Join(m.mirror, "pics"), "new.txt") },
	}
}

func emptiedPacked(t *testing.T) emptiedPlace {
	m := newMachine(t, "layout = \"packed\"\nencrypted = false\n", "docs")
	m.indexAndSync(t, "--init")
	runCLI(t, "--config", m.cfgPath, "verify", "backup")
	runCLI(t, "--config", m.cfgPath, "offload", "docs", ".")
	pack := onlyPack(t, m.dest)
	putBack := setAside(t, pack)
	writeTestFile(t, m.cfgPath, string(readTestFile(t, m.cfgPath))+overdueSoon)
	return emptiedPlace{
		name: "backup", config: m.cfgPath, db: filepath.Join(m.home, "index.db"),
		volume: "docs", dir: m.path("docs"), files: [2]string{"a.txt", "sub/b.txt"},
		held: []string{pack}, putBack: putBack,
		loseNew: func(t *testing.T) {
			added := onlyPack(t, m.dest)
			removeAll(t, filepath.Dir(added), filepath.Base(added))
		},
	}
}

func emptiedMachine(t *testing.T) emptiedPlace {
	f := newHubFixture(t)
	f.free("one.txt", "two.txt")
	held := []string{filepath.Join(f.hubs, "one.txt"), filepath.Join(f.hubs, "two.txt")}
	writeTestFile(t, f.configPath, string(readTestFile(t, f.configPath))+overdueSoon)
	return emptiedPlace{
		name: "nas", config: f.configPath, db: filepath.Join(filepath.Dir(f.configPath), "index.db"),
		volume: "pics", dir: f.laptop, files: [2]string{"one.txt", "two.txt"},
		held: held, putBack: setAside(t, held...),
		loseNew: func(t *testing.T) {
			f.run("offload", "pics", "new.txt")
			f.hubRemoves("new.txt")
		},
	}
}

func (p emptiedPlace) run(t *testing.T, args ...string) string {
	t.Helper()
	return runCLI(t, append([]string{"--config", p.config}, args...)...)
}

func (p emptiedPlace) status(t *testing.T) string {
	t.Helper()
	isolateConfig(t)
	out, _ := runAnyway([]string{"--config", p.config, "status"})
	return out
}

// checkedAt is when the last check of the place that counts started, or zero.
func (p emptiedPlace) checkedAt(t *testing.T) int64 {
	t.Helper()
	s, err := store.Open(p.db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	history, err := s.VerifyHistory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return history.Checked[p.name]
}

// foundLost runs a verify of the place that finds a loss, after which status is
// red.
func (p emptiedPlace) foundLost(t *testing.T) {
	t.Helper()
	_, _ = runCLIExpectErr(t, "--config", p.config, "verify", p.name)
	wantContains(t, p.status(t), "overall: red")
}

// wantRefused puts a file with the content of the first one the place lost into
// the folder, which offload keeps and status doesn't call safe, and takes it
// out again.
func (p emptiedPlace) wantRefused(t *testing.T, content []byte) {
	t.Helper()
	copyOfLost := filepath.Join(p.dir, "again.txt")
	writeTestFile(t, copyOfLost, string(content))
	p.run(t, "index", p.volume)
	wantContains(t, p.run(t, "offload", p.volume, "again.txt", "--dry-run"), "offloaded=0 not_durable=1")
	requireLacks(t, p.status(t), "overall: green")
	if err := os.Remove(copyOfLost); err != nil {
		t.Fatal(err)
	}
	p.run(t, "index", p.volume)
}

// The tombstones of everything a place lost end its alarm also where it has
// nothing left, and status stays green through the next check, which confirms
// nothing and so dates none. Offload takes the place for no copy. A copy that
// comes back and is lost again turns status red again, and so does the loss of
// what a later sync brings.
func TestCLITombstoneEndsTheAlarmOfAPlaceThatLostEverything(t *testing.T) {
	contents := map[string]string{"mirror": "first", "packed": "docs alpha", "machine": "content of one.txt"}
	for kind, empty := range map[string]func(*testing.T) emptiedPlace{
		"mirror": emptiedMirror, "packed": emptiedPacked, "machine": emptiedMachine,
	} {
		t.Run(kind, func(t *testing.T) {
			p := empty(t)
			time.Sleep(1100 * time.Millisecond)
			p.foundLost(t)
			checked := p.checkedAt(t)

			wantContains(t, p.run(t, "tombstone", p.volume, p.files[0]), p.name+alarmStays)
			wantContains(t, p.status(t), "overall: red")
			wantContains(t, p.run(t, "tombstone", p.volume, p.files[1]), p.name+alarmEnded)
			wantContains(t, p.status(t), "overall: green")
			p.wantRefused(t, []byte(contents[kind]))

			p.run(t, "verify", p.name)
			wantContains(t, p.status(t), "overall: green")
			if got := p.checkedAt(t); got != checked {
				t.Errorf("the pass over the empty place is dated as a check: %d, want %d", got, checked)
			}
			p.wantRefused(t, []byte(contents[kind]))

			p.putBack(t)
			p.run(t, "verify", p.name)
			wantContains(t, p.status(t), "overall: green")
			removeAll(t, filepath.Dir(p.held[0]), filepath.Base(p.held[0]))
			p.foundLost(t)
			p.run(t, "tombstone", p.volume, ".")
			wantContains(t, p.status(t), "overall: green")

			writeTestFile(t, filepath.Join(p.dir, "new.txt"), "new")
			p.run(t, "index", p.volume)
			p.run(t, "sync", p.volume)
			p.loseNew(t)
			p.foundLost(t)
		})
	}
}

// A file that is still in the folder keeps the alarm of a place that lost it
// with everything else.
func TestCLITombstoneKeepsTheAlarmOfAnEmptiedPlaceForAFileOnDisk(t *testing.T) {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "hello", "kept.txt": "kept"})
	m.offload(t)
	removeAll(t, filepath.Join(m.mirror, "pics"), "a.txt", "kept.txt")
	_, _ = runCLIExpectErr(t, "--config", m.config, "verify", "usb")

	wantContains(t, m.run(t, "tombstone", "pics", "a.txt"), "usb"+alarmStays)
	m.wantRed(t)
}

// editedPlace is a destination that holds every version of the files of volume.
type editedPlace struct {
	emptiedPlace
	// root is the folder of the destination.
	root string
	// held lists the files there that hold content of the volume.
	held func(t *testing.T) []string
}

func editedMirror(t *testing.T) editedPlace {
	m := setupMirrorCLI(t, map[string]string{"a.txt": "first"})
	held := filepath.Join(m.mirror, "pics")
	return editedPlace{
		emptiedPlace: emptiedPlace{name: "usb", config: m.config, db: filepath.Join(filepath.Dir(m.config), "index.db"), volume: "pics", dir: m.volume},
		root:         m.mirror,
		held: func(t *testing.T) (files []string) {
			err := filepath.WalkDir(held, func(path string, entry os.DirEntry, err error) error {
				if err == nil && entry.Name() == sync.IndexDirName {
					return filepath.SkipDir
				}
				if err == nil && !entry.IsDir() && entry.Name() != volmark.MarkerName {
					files = append(files, path)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			return files
		},
	}
}

func editedPacked(t *testing.T) editedPlace {
	m := newMachine(t, "layout = \"packed\"\nencrypted = false\n", "docs")
	m.indexAndSync(t, "--init")
	return editedPlace{
		emptiedPlace: emptiedPlace{name: "backup", config: m.cfgPath, db: filepath.Join(m.home, "index.db"), volume: "docs", dir: m.path("docs")},
		root:         m.dest,
		held: func(t *testing.T) []string {
			packs, err := filepath.Glob(filepath.Join(m.dest, "packs", "*"))
			if err != nil {
				t.Fatal(err)
			}
			return slices.DeleteFunc(packs, func(pack string) bool { return strings.HasPrefix(filepath.Base(pack), "map-") })
		},
	}
}

// empty takes away the content of every file the place holds.
func (p editedPlace) empty(t *testing.T) {
	t.Helper()
	files := p.held(t)
	if len(files) == 0 {
		t.Fatal("the place holds nothing")
	}
	for _, file := range files {
		removeAll(t, filepath.Dir(file), filepath.Base(file))
	}
}

// loseNewest takes away what the last sync brought, and has a verify pass find
// it gone.
func (p editedPlace) loseNewest(t *testing.T) {
	t.Helper()
	modified := func(file string) time.Time {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	newest := slices.MaxFunc(p.held(t), func(a, b string) int { return modified(a).Compare(modified(b)) })
	removeAll(t, filepath.Dir(newest), filepath.Base(newest))
	p.foundLost(t)
}

var editedPlaces = map[string]func(*testing.T) editedPlace{"mirror": editedMirror, "packed": editedPacked}

// write puts content into the file name of the folder and backs the folder up.
func (p editedPlace) write(t *testing.T, name, content string) {
	t.Helper()
	writeTestFile(t, filepath.Join(p.dir, name), content)
	p.backUp(t)
}

func (p editedPlace) backUp(t *testing.T) {
	t.Helper()
	p.run(t, "index", p.volume)
	p.run(t, "sync", p.volume)
}

// loseEverything offloads the named files, then takes away all that the place
// holds and has a verify pass find it gone.
func (p editedPlace) loseEverything(t *testing.T, offloaded ...string) {
	t.Helper()
	p.run(t, "verify", p.name)
	p.run(t, append([]string{"offload", p.volume}, offloaded...)...)
	p.empty(t)
	p.foundLost(t)
}

// A tombstone answers for the older versions of its file too, so one of them
// ends the alarm of a place that lost all versions of the file.
func TestCLITombstoneAnswersForOlderVersions(t *testing.T) {
	for kind, edited := range editedPlaces {
		t.Run(kind, func(t *testing.T) {
			p := edited(t)
			p.write(t, "a.txt", "second")
			p.write(t, "a.txt", "third")
			p.loseEverything(t, ".")

			wantContains(t, p.run(t, "tombstone", p.volume, "."), p.name+alarmEnded)
			wantContains(t, p.status(t), "overall: green")
			p.run(t, "verify", p.name)
			wantContains(t, p.status(t), "overall: green")
		})
	}
}

// A tombstone accepts the older versions that were known to be lost when it was
// placed. One that is lost later keeps the alarm, whichever tombstones follow,
// also where it was another file of the same name.
func TestCLITombstoneAcceptsNoOlderVersionLostLater(t *testing.T) {
	for kind, edited := range editedPlaces {
		for name, deleted := range map[string]bool{"edited": false, "deleted and written anew": true} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				p := edited(t)
				p.write(t, "a.txt", "the older version")
				p.write(t, "other.txt", "the other file")
				if deleted {
					removeAll(t, p.dir, "a.txt")
					p.backUp(t)
				}
				p.write(t, "a.txt", "the newest version")
				p.run(t, "verify", p.name)
				p.run(t, "offload", p.volume, ".")

				p.loseNewest(t)
				wantContains(t, p.run(t, "tombstone", p.volume, "a.txt"), p.name+alarmEnded)
				p.empty(t)
				p.foundLost(t)
				wantContains(t, p.run(t, "tombstone", p.volume, "."), p.name+alarmStays)
				wantContains(t, p.status(t), "overall: red")

				p.clearAlarm(t)
				wantContains(t, p.status(t), "overall: green")
			})
		}
	}
}

// loseADeletedFile gives the place an edited file and a deleted one, and takes
// away everything it holds after the offload of the rest.
func (p editedPlace) loseADeletedFile(t *testing.T) {
	t.Helper()
	p.write(t, "a.txt", "second")
	p.write(t, "gone.txt", "deleted later")
	removeAll(t, p.dir, "gone.txt")
	p.backUp(t)
	p.loseEverything(t, ".")
}

// clearAlarm ends the alarm of the place by hand, which accepts the older
// versions too.
func (p editedPlace) clearAlarm(t *testing.T) string {
	t.Helper()
	return p.run(t, "verify", "clear-alarm", p.name)
}

// Once every loss of a place that lost all it held is accepted, its failed
// verify no longer stands, also when a later one can't read the place. That
// dates no check and makes no copy, and a new loss turns status red.
func TestCLIClearAlarmEndsTheFailedCheckOfAnEmptiedPlace(t *testing.T) {
	for kind, edited := range editedPlaces {
		t.Run(kind, func(t *testing.T) {
			p := edited(t)
			p.loseADeletedFile(t)
			wantContains(t, p.run(t, "tombstone", p.volume, "."), p.name+alarmStays)
			wantContains(t, p.status(t), "overall: red")
			checked := p.checkedAt(t)

			requireLacks(t, p.clearAlarm(t), "stays amber")
			wantContains(t, p.status(t), "overall: green")
			p.run(t, "verify", p.name)
			wantContains(t, p.status(t), "overall: green")
			p.wantRefused(t, []byte("second"))

			putBack := setAside(t, p.root)
			_, _ = runCLIExpectErr(t, "--config", p.config, "verify", p.name)
			wantContains(t, p.status(t), "overall: green")
			putBack(t)
			if got := p.checkedAt(t); got != checked {
				t.Errorf("the empty place is dated as checked: %d, want %d", got, checked)
			}

			p.write(t, "new.txt", "new")
			p.empty(t)
			p.foundLost(t)
		})
	}
}

// Without a tombstone an offloaded file that the emptied place lost keeps status
// off green, and a lost file that is still on disk keeps the failed verify, also
// where no offload requires the place.
func TestCLIClearAlarmKeepsStatusAmberForAFileThatIsLacking(t *testing.T) {
	for kind, edited := range editedPlaces {
		t.Run(kind+"/offloaded", func(t *testing.T) {
			p := edited(t)
			p.loseEverything(t, ".")
			p.clearAlarm(t)
			out := p.status(t)
			requireContains(t, out, "overall: amber", "no proven copy")
		})
		t.Run(kind+"/on disk", func(t *testing.T) {
			p := edited(t)
			p.write(t, "kept.txt", "kept")
			p.loseEverything(t, "a.txt")
			config := string(readTestFile(t, p.config))
			writeTestFile(t, p.config, strings.ReplaceAll(config, "offload_requires = [\""+p.name+"\"]\n", ""))
			p.run(t, "tombstone", p.volume, "a.txt")

			wantContains(t, p.clearAlarm(t), "stays amber")
			requireContains(t, p.status(t), "overall: amber", "verify failed")
		})
	}
}
