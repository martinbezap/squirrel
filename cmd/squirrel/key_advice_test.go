package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// keyPool is five keys by name, in the order they were created: A, B and C are
// this machine's, X and Y another one's.
type keyPool map[byte]string

const poolOrder = "ABCXY"

// created is the place of a key line in the order the keys were created.
func (p keyPool) created(line string) int {
	return slices.IndexFunc([]byte(poolOrder), func(name byte) bool { return p[name] == line })
}

func newKeyPool(t *testing.T) keyPool {
	t.Helper()
	pool := keyPool{}
	for _, name := range []byte(poolOrder) {
		content, err := keys.AddKey(nil, time.Now())
		if err != nil {
			t.Fatalf("AddKey: %v", err)
		}
		pool[name] = keyLines(string(content))[0]
	}
	return pool
}

// file is a key file or kit that holds the named keys.
func (p keyPool) file(names string) string {
	content := "# squirrel key file\n"
	for _, name := range []byte(names) {
		content += p[name] + "\n"
	}
	return content
}

func (p keyPool) prints(names string) []string {
	var prints []string
	for _, name := range []byte(names) {
		k, err := keys.Parse([]byte(p[name]))
		if err != nil {
			panic(err)
		}
		prints = append(prints, k.Fingerprints()...)
	}
	return prints
}

type keyFileState struct {
	// content is what the file holds, on whatever disk; kit names the keys a
	// kit "the same as the file" holds.
	content func(keyPool) string
	kit     string
	missing bool
	mode    os.FileMode
	// unplugged puts the file on a disk that is not connected, behind a link.
	unplugged bool
}

var keyFileStates = map[string]keyFileState{
	"missing":               {missing: true, kit: "AB"},
	"blank":                 {content: func(keyPool) string { return "# only a comment\n\n" }, kit: "AB"},
	"unreadable":            {content: func(p keyPool) string { return p.file("AB") }, kit: "AB", mode: 0o000},
	"dangling link":         {content: func(p keyPool) string { return p.file("AB") }, kit: "AB", unplugged: true},
	"damaged":               {content: func(p keyPool) string { s := p.file("AB"); return s[:len(s)-10] }, kit: "AB"},
	"complete":              {content: func(p keyPool) string { return p.file("AB") }, kit: "AB"},
	"lacking a key":         {content: func(p keyPool) string { return p.file("A") }, kit: "A"},
	"other keys only":       {content: func(p keyPool) string { return p.file("X") }, kit: "X"},
	"lacking the older key": {content: func(p keyPool) string { return p.file("B") }, kit: "B"},
	"another order":         {content: func(p keyPool) string { return p.file("BA") }, kit: "BA"},
	"only key wrapped": {content: func(p keyPool) string {
		return "# squirrel key file\n" + p['A'][:40] + "\n" + p['A'][40:] + "\n"
	}, kit: "A"},
	"only key in UTF-16": {content: func(p keyPool) string { return utf16Text(p.file("A")) }, kit: "A"},
}

// utf16Text is ASCII text as an editor saves it in UTF-16.
func utf16Text(text string) string {
	encoded := []byte{0xff, 0xfe}
	for _, c := range []byte(text) {
		encoded = append(encoded, c, 0)
	}
	return string(encoded)
}

// unwrapped takes out of text what a key survives: the zero bytes of UTF-16,
// quotes and line ends.
var unwrapped = strings.NewReplacer("\x00", "", `"`, "", "\r", "", "\n", "")

// recordStates name the keys of the newest kit check; "-" is no check at all
// and "" the record that every key is lost.
var recordStates = map[string]string{
	"none": "-", "all lost": "", "older": "A", "same": "AB", "newer": "ABC", "other keys only": "X",
}

var kitStates = []string{"nothing", "same as the file", "all recorded keys", "older", "other keys"}

func kitNames(kit, sameAsFile, recorded string) string {
	switch kit {
	case "nothing":
		return ""
	case "same as the file":
		return sameAsFile
	case "older":
		return "A"
	case "other keys":
		return "Y"
	}
	if recorded == "-" || recorded == "" {
		return "ABC"
	}
	return recorded
}

// keyUser is someone who does what squirrel prints: they edit the key file and
// add entries to their password manager, and never throw one away.
type keyUser struct {
	keyFixture
	pool keyPool
	// kit is the entry they paste, "" when they have none.
	kit     string
	entries []string
	kept    []string
	state   keyFileState
	// held is every secret key line they ever had somewhere.
	held map[string]bool
}

func newKeyUser(t *testing.T, pool keyPool, state keyFileState, database []byte, kit string) *keyUser {
	t.Helper()
	u := &keyUser{keyFixture: newKeyFixture(t), pool: pool, state: state, held: map[string]bool{}}
	if err := os.WriteFile(u.dbPath, database, 0o600); err != nil {
		t.Fatalf("write database: %v", err)
	}
	if kit != "" {
		u.kit = pool.file(kit)
		u.entries = []string{u.kit}
	}
	switch {
	case state.missing:
	case state.unplugged:
		disk := filepath.Join(filepath.Dir(u.configPath), "disk")
		u.writeKeys(filepath.Join(disk+".off", "key.txt"), state.content(pool))
		if err := os.Symlink(filepath.Join(disk, "key.txt"), u.keyPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	default:
		u.writeKeys(u.keyPath, state.content(pool))
		if state.mode == 0 && state.content(pool) != "" {
			return u
		}
		if err := os.Chmod(u.keyPath, state.mode); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		if _, err := os.ReadFile(u.keyPath); err == nil {
			t.Skip("this user reads a file without permission to")
		}
	}
	return u
}

func (u *keyUser) writeKeys(path, content string) {
	u.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		u.t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		u.t.Fatalf("write %s: %v", path, err)
	}
}

// keyFileContent reads the key file wherever it is, readable or not.
func (u *keyUser) keyFileContent() string {
	u.t.Helper()
	content, err := os.ReadFile(u.keyPath)
	if err == nil {
		return string(content)
	}
	switch {
	case u.state.missing, errors.Is(err, os.ErrNotExist) && !u.state.unplugged:
		return ""
	}
	return u.state.content(u.pool)
}

// nothingThrownAway fails when a key the user had is nowhere any more, whole or
// in an odd form.
func (u *keyUser) nothingThrownAway() {
	u.t.Helper()
	places := slices.Concat(u.entries, u.kept, []string{u.keyFileContent()})
	everything := strings.Join(places, "\n")
	for i, place := range places {
		places[i] = unwrapped.Replace(place)
	}
	recoverable := strings.Join(places, "\n")
	for line := range u.held {
		if !strings.Contains(everything, line) && !strings.Contains(recoverable, line) {
			u.t.Fatalf("a key is in no place any more")
		}
	}
	for _, line := range u.pool {
		if strings.Contains(recoverable, line) {
			u.held[line] = true
		}
	}
	for _, line := range keyLines(everything) {
		u.held[line] = true
	}
}

// statusLines is what `squirrel status` says about the key file on a node with
// an encrypted destination.
func (u *keyUser) statusLines() []string {
	u.t.Helper()
	cfg, err := config.Load(u.configPath)
	if err != nil {
		u.t.Fatalf("config.Load: %v", err)
	}
	cfg.Destinations["cloudbox"] = &config.Destination{Name: "cloudbox", Format: config.FormatEncrypted}
	s, err := store.Open(u.dbPath)
	if err != nil {
		u.t.Fatalf("store.Open: %v", err)
	}
	defer s.Close()
	rep, err := status.Build(context.Background(), s, cfg)
	if err != nil {
		u.t.Fatalf("status.Build: %v", err)
	}
	lines := rep.Keys.Warnings
	if rep.Keys.Reminder != "" {
		lines = append(lines, rep.Keys.Reminder)
	}
	wantNoKey(u.t, lines...)
	return lines
}

// check runs `key check`, pasting the user's kit, or nothing.
func (u *keyUser) check(kit string) (string, error) {
	u.t.Helper()
	out, err := u.keyCheck(kit + typedEnd)
	said := out
	if err != nil {
		said += err.Error()
	}
	wantNoKey(u.t, said)
	return said, err
}

// startKeyNew runs `key new` and gives up at its first prompt.
func (u *keyUser) startKeyNew() error {
	u.t.Helper()
	before := u.keyFileContent()
	out, err := u.keyNew(types(typedCancel))
	if err == nil {
		u.t.Fatalf("key new succeeded after Ctrl-C:\n%s", out)
	}
	wantNoKey(u.t, err.Error())
	if u.keyFileContent() != before {
		u.t.Fatalf("key new changed the key file")
	}
	return err
}

// commandsAgree checks that status, `key new` and `key check` answer a key file
// that stands in the way with one and the same line, and record nothing.
func (u *keyUser) commandsAgree() {
	u.t.Helper()
	lines := u.statusLines()
	recorded, _ := u.recorded()
	newErr := u.startKeyNew()
	file := status.InspectKeyFile(u.keyPath)
	blocking := slices.IndexFunc(lines, func(line string) bool {
		return line == file.Trouble() || line == file.LackingLine(recorded)
	})
	if blocking < 0 {
		if !errors.Is(newErr, errKitCancelled) {
			u.t.Fatalf("key new refused without status saying why: %v\nstatus: %q", newErr, lines)
		}
		return
	}
	line := lines[blocking]
	if got := newErr.Error(); got != line && got != "no new key: "+line {
		u.t.Errorf("key new says %q, status %q", got, line)
	}
	if file.NoKey() {
		return
	}
	pastes := []string{""}
	if file.Trouble() != "" {
		pastes = append(pastes, u.kit)
	}
	for _, kit := range pastes {
		if _, err := u.check(kit); err == nil || err.Error() != line {
			u.t.Errorf("key check says %v, status %q", err, line)
		}
	}
	if after, _ := u.recorded(); after.AtNs != recorded.AtNs {
		u.t.Fatalf("a kit check was recorded")
	}
}

var (
	lackedKeys  = regexp.MustCompile(`lacks keys? ([0-9a-f, ]+), which a kit check`)
	damagedLine = regexp.MustCompile(`: line (\d+)`)
)

// follow does what said asks for, and no more than it says.
func (u *keyUser) follow(said string) {
	u.t.Helper()
	said = strings.Join(strings.Fields(said), " ")
	has := func(s string) bool { return strings.Contains(said, s) }
	switch {
	case has("make the file readable, or connect the disk"):
		u.reconnect()
	case has("take that line alone out"):
		u.repair(said)
	case has("copy what is missing in"):
		u.copyIn(said)
	case has("there is no key file to compare with"):
		u.writeKeys(u.keyPath, u.kit)
	case has("save your recovery kit there"):
		if u.kit != "" {
			u.writeKeys(u.keyPath, u.kit)
		} else if has("first setup") {
			u.firstSetup()
		}
	case has("Keep both."):
		if has("copy each key that the key file lacks into it") && !strings.Contains(u.kit, u.pool['Y']) {
			u.merge(keyLines(u.kit), has("in the order the keys were created"))
		}
		if has("save the key file as a new kit") {
			u.saveNewKit()
		}
	case has("save the key file as a new one"):
		u.saveNewKit()
	case has("kit check due"), has("there is no kit either"):
	default:
		u.t.Fatalf("no advice to follow in:\n%s", said)
	}
	u.nothingThrownAway()
}

// agreesWithStatus checks what `key check` answers to a kit that differs: it
// marks as recorded exactly the keys `status` knows of, and leaves the line of
// `status` to `status`.
func (u *keyUser) agreesWithStatus() {
	u.t.Helper()
	file := status.InspectKeyFile(u.keyPath)
	if file.Parsed == nil || u.kit == "" {
		return
	}
	kit, err := keys.Parse([]byte(u.kit))
	if err != nil {
		u.t.Fatalf("keys.Parse: %v", err)
	}
	diff := keys.Compare(file.Parsed, kit)
	if diff.Match() {
		return
	}
	recorded, _ := u.recorded()
	said, err := u.check(u.kit)
	if err == nil {
		u.t.Fatalf("matched a kit that differs:\n%s", said)
	}
	wantContains(u.t, said, "Keep both.")
	for holder, lacked := range map[string][]string{"the kit": diff.KitLacks, "the key file": diff.KeyFileLacks} {
		for _, key := range lacked {
			marked := strings.Contains(said, holder+" lacks key "+key+" (recorded by an earlier check)")
			if marked != slices.Contains(recorded.Fingerprints, key) {
				u.t.Errorf("key %s is marked %v:\n%s", key, marked, said)
			}
		}
	}
	if line := file.LackingLine(recorded); line != "" && strings.Contains(said, line) {
		u.t.Errorf("repeats the line of status:\n%s", said)
	}
}

func (u *keyUser) reconnect() {
	u.t.Helper()
	if u.state.unplugged {
		disk := filepath.Join(filepath.Dir(u.configPath), "disk")
		if err := os.Rename(disk+".off", disk); err != nil {
			u.t.Fatalf("connect the disk: %v", err)
		}
		return
	}
	if err := os.Chmod(u.keyPath, 0o600); err != nil {
		u.t.Fatalf("chmod: %v", err)
	}
}

// repair mends the key file as far as said tells how.
func (u *keyUser) repair(said string) {
	u.t.Helper()
	has := func(s string) bool { return strings.Contains(said, s) }
	number, err := strconv.Atoi(damagedLine.FindStringSubmatch(said)[1])
	if err != nil {
		u.t.Fatalf("line number: %v", err)
	}
	content := u.keyFileContent()
	if has("keep a copy of the file") {
		u.kept = append(u.kept, content)
	}
	if plain, found := strings.CutPrefix(content, "\xff\xfe"); found && has("not UTF-16") {
		u.writeKeys(u.keyPath, strings.ReplaceAll(plain, "\x00", ""))
		return
	}
	lines := strings.Split(content, "\n")
	at := number - 1
	damaged := strings.TrimSpace(lines[at])
	whole := keyLines(u.kit)
	inKit := slices.IndexFunc(whole, func(line string) bool { return strings.HasPrefix(line, damaged) })
	switch {
	case has("A key is one line") && u.isKey(lines[at:], 2):
		lines = slices.Replace(lines, at, at+2, lines[at]+lines[at+1])
	case has("from your recovery kit") && inKit >= 0:
		lines[at] = whole[inKit]
	default:
		lines = slices.Delete(lines, at, at+1)
	}
	u.writeKeys(u.keyPath, strings.Join(lines, "\n"))
}

// isKey reports that the first n lines are one key, broken apart.
func (u *keyUser) isKey(lines []string, n int) bool {
	if len(lines) < n {
		return false
	}
	_, err := keys.Parse([]byte(strings.Join(lines[:n], "")))
	return err == nil
}

// copyIn takes the keys said names from any kit that holds them.
func (u *keyUser) copyIn(said string) {
	u.t.Helper()
	lacking := strings.Split(lackedKeys.FindStringSubmatch(said)[1], ", ")
	var found []string
	for _, line := range keyLines(strings.Join(u.entries, "\n")) {
		k, err := keys.Parse([]byte(line))
		if err == nil && slices.Contains(lacking, k.Fingerprints()[0]) {
			found = append(found, line)
		}
	}
	if len(found) > 0 {
		u.merge(found, strings.Contains(said, "each line to its place"))
		return
	}
	if strings.Contains(said, "save the key file as a new kit") {
		u.saveNewKit()
	}
}

// merge copies the lines the key file lacks into it: at its end, or in the
// order the keys were created. With none lacking it leaves the file alone.
func (u *keyUser) merge(lines []string, inOrder bool) {
	u.t.Helper()
	all := keyLines(u.keyFileContent())
	held := len(all)
	for _, line := range lines {
		if !slices.Contains(all, line) {
			all = append(all, line)
		}
	}
	if len(all) == held {
		return
	}
	if inOrder {
		slices.SortFunc(all, func(a, b string) int { return u.pool.created(a) - u.pool.created(b) })
	}
	u.writeKeys(u.keyPath, "# squirrel key file\n"+strings.Join(all, "\n")+"\n")
}

func (u *keyUser) saveNewKit() {
	u.t.Helper()
	u.kit = u.keyFileContent()
	u.entries = append(u.entries, u.kit)
}

func (u *keyUser) firstSetup() {
	u.t.Helper()
	out, err := u.keyNew(func(shown string) string {
		u.kit = strings.ReplaceAll(shownKit(shown), "\r\n", "\n")
		return u.kit + typedEnd
	})
	if err != nil {
		u.t.Fatalf("key new: %v\n%s", err, out)
	}
	u.entries = append(u.entries, u.kit)
}

// finish follows what squirrel says until a kit check is recorded.
func (u *keyUser) finish() {
	u.t.Helper()
	for range 6 {
		if lines := u.statusLines(); len(lines) > 0 {
			u.follow(lines[0])
		}
		pasted := u.kit
		before, _ := u.recorded()
		said, err := u.check(pasted)
		u.nothingThrownAway()
		if err == nil {
			u.endsRight(before, said, pasted)
			return
		}
		u.follow(said)
	}
	u.t.Fatalf("the advice leads nowhere")
}

func (u *keyUser) endsRight(before store.KitCheck, said, pasted string) {
	u.t.Helper()
	if strings.Contains(said, "there is no key file and no kit") {
		if len(u.entries) > 0 || status.InspectKeyFile(u.keyPath).Fingerprints != nil {
			u.t.Fatalf("records every key as lost while one is left:\n%s", said)
		}
		left := unwrapped.Replace(u.keyFileContent()) + " " + unwrapped.Replace(strings.Join(u.kept, " "))
		for _, line := range u.pool {
			if strings.Contains(left, line) {
				u.t.Fatalf("records a loss while a key is left in a copy:\n%s", said)
			}
		}
		u.wantRecorded()
		return
	}
	wantContains(u.t, said, "The kit matches")
	held := status.InspectKeyFile(u.keyPath).Fingerprints
	kit, err := keys.Parse([]byte(pasted))
	if err != nil || !slices.Equal(kit.Fingerprints(), held) {
		u.t.Fatalf("matched a kit that differs from the key file:\n%s", said)
	}
	u.wantRecorded(held...)
	for _, gone := range keys.Lacking(before.Fingerprints, held) {
		wantContains(u.t, said, "Neither holds", gone)
	}
}

// databases returns an index with each record state in it.
func databases(t *testing.T, pool keyPool) map[string][]byte {
	t.Helper()
	built := map[string][]byte{}
	for name, recorded := range recordStates {
		path := filepath.Join(t.TempDir(), "index.db")
		s, err := store.Open(path)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		if recorded != "-" {
			if _, err := s.RecordKitCheck(context.Background(), pool.prints(recorded)); err != nil {
				t.Fatalf("RecordKitCheck: %v", err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if built[name], err = os.ReadFile(path); err != nil {
			t.Fatalf("read database: %v", err)
		}
	}
	return built
}

// Whatever the key file, the record and the kit hold, doing what squirrel says
// ends in a recorded match, or records a loss when no key is left, and takes no
// key from the user on the way.
func TestKeyAdviceLeadsOutOfEveryState(t *testing.T) {
	useFakeTerminal(t)
	pool := newKeyPool(t)
	indexes := databases(t, pool)
	for fileName, state := range keyFileStates {
		for recordName, recorded := range recordStates {
			for _, kitState := range kitStates {
				t.Run(fileName+"/record "+recordName+"/kit "+kitState, func(t *testing.T) {
					t.Parallel()
					u := newKeyUser(t, pool, state, indexes[recordName], kitNames(kitState, state.kit, recorded))
					u.nothingThrownAway()
					u.commandsAgree()
					u.agreesWithStatus()
					u.finish()
				})
			}
		}
	}
}

// An older kit beside a newer key file ends with both keys, in the order they
// were created. The same keys in another order stay as the key file has them,
// since a root may ask for that order.
func TestKeyCheckLeadsToBothKeys(t *testing.T) {
	useFakeTerminal(t)
	pool := newKeyPool(t)
	indexes := databases(t, pool)
	for name, c := range map[string]struct{ file, kit, ends string }{
		"an older kit":  {"lacking the older key", "A", "AB"},
		"another order": {"another order", "AB", "BA"},
	} {
		t.Run(name, func(t *testing.T) {
			u := newKeyUser(t, pool, keyFileStates[c.file], indexes["same"], c.kit)
			u.nothingThrownAway()
			said, err := u.check(u.kit)
			if err == nil {
				t.Fatalf("key check succeeded:\n%s", said)
			}
			u.follow(said)
			if said, err = u.check(u.kit); err != nil {
				t.Fatalf("key check: %v\n%s", err, said)
			}
			u.wantRecorded(pool.prints(c.ends)...)
		})
	}
}
