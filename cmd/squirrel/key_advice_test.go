package main

import (
	"bytes"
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
	"missing":         {missing: true, kit: "AB"},
	"blank":           {content: func(keyPool) string { return "# only a comment\n\n" }, kit: "AB"},
	"unreadable":      {content: func(p keyPool) string { return p.file("AB") }, kit: "AB", mode: 0o000},
	"dangling link":   {content: func(p keyPool) string { return p.file("AB") }, kit: "AB", unplugged: true},
	"damaged":         {content: func(p keyPool) string { s := p.file("AB"); return s[:len(s)-10] }, kit: "AB"},
	"complete":        {content: func(p keyPool) string { return p.file("AB") }, kit: "AB"},
	"lacking a key":   {content: func(p keyPool) string { return p.file("A") }, kit: "A"},
	"other keys only": {content: func(p keyPool) string { return p.file("X") }, kit: "X"},
}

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

// nothingThrownAway fails when a key line the user had is nowhere any more.
func (u *keyUser) nothingThrownAway() {
	u.t.Helper()
	places := slices.Concat(u.entries, u.kept, []string{u.keyFileContent()})
	everything := strings.Join(places, "\n")
	for line := range u.held {
		if !strings.Contains(everything, line) {
			u.t.Fatalf("a key line is in no place any more")
		}
	}
	for _, line := range keyLines(everything) {
		u.held[line] = true
	}
}

var lossClaim = regexp.MustCompile(`lost|be opened`)

// sound checks what every line about a key has to keep to.
func (u *keyUser) sound(printed string) {
	u.t.Helper()
	// The test's own folder names would read as words of the message.
	text := strings.ReplaceAll(printed, filepath.Dir(u.configPath), "DIR")
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r", ""), "\n", " ")
	for _, advice := range []string{"aside", "move the", "delete", "in place of", "Replace", "outdated"} {
		if strings.Contains(text, advice) {
			u.t.Errorf("advises to give something up (%q):\n%s", advice, printed)
		}
	}
	for _, sentence := range strings.Split(text, ". ") {
		if lossClaim.MatchString(sentence) && !strings.Contains(sentence, "If ") && !strings.Contains(sentence, "Without ") {
			u.t.Errorf("claims a loss outright: %q", sentence)
		}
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
	cfg.Destinations["cloudbox"] = &config.Destination{Name: "cloudbox", Encrypted: true}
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
	for _, line := range lines {
		u.sound(line)
		wantNoKey(u.t, line)
	}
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
	u.sound(said)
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
	u.sound(out + err.Error())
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

// follow does what said asks for.
func (u *keyUser) follow(said string) {
	u.t.Helper()
	has := func(s string) bool { return strings.Contains(said, s) }
	switch {
	case has("make the file readable, or connect the disk"):
		u.reconnect()
	case has("take only that line out"):
		u.repair(said)
	case has("They share no key"):
		u.saveNewKit()
	case has("copy what is missing in"):
		u.copyIn(strings.Split(lackedKeys.FindStringSubmatch(said)[1], ", "))
	case has("there is no key file to compare with"):
		u.writeKeys(u.keyPath, u.kit)
	case has("save your recovery kit there"):
		if u.kit != "" {
			u.writeKeys(u.keyPath, u.kit)
		} else if has("first setup") {
			u.firstSetup()
		}
	case has("Put each key that"):
		u.wantSharedKey(said)
		u.merge(keyLines(u.kit))
		u.saveNewKit()
	case has("save the key file as a new one"):
		u.saveNewKit()
	case has("kit check due"), has("there is no kit either"):
	default:
		u.t.Fatalf("no advice to follow in:\n%s", said)
	}
	u.nothingThrownAway()
}

func (u *keyUser) sharesKey() bool {
	held := keyLines(u.keyFileContent())
	return slices.ContainsFunc(keyLines(u.kit), func(line string) bool { return slices.Contains(held, line) })
}

// kitOfOtherKeys checks what `key check` answers to a kit with no key in common
// with the key file: the line for a lacking key when the kit holds every
// recorded one, and to change neither when it doesn't.
func (u *keyUser) kitOfOtherKeys() {
	u.t.Helper()
	file := status.InspectKeyFile(u.keyPath)
	if len(file.Fingerprints) == 0 || u.kit == "" || u.sharesKey() {
		return
	}
	kit, err := keys.Parse([]byte(u.kit))
	if err != nil {
		u.t.Fatalf("keys.Parse: %v", err)
	}
	recorded, _ := u.recorded()
	said, err := u.check(u.kit)
	if err == nil {
		u.t.Fatalf("matched a kit with no key in common:\n%s", said)
	}
	if len(recorded.Fingerprints) > 0 && len(recorded.Lacking(kit.Fingerprints())) == 0 {
		wantContains(u.t, said, file.LackingLine(recorded))
		return
	}
	_, advice, found := strings.Cut(said, "They share no key")
	if !found {
		u.t.Fatalf("does not say that they share no key:\n%s", said)
	}
	wantContains(u.t, advice, append([]string{"change neither"}, recorded.Fingerprints...)...)
	if strings.Contains(advice, "into") {
		u.t.Errorf("says to copy into the key file:\n%s", said)
	}
}

// wantSharedKey keeps a kit with no key in common from being mixed into the key
// file.
func (u *keyUser) wantSharedKey(said string) {
	u.t.Helper()
	if !u.sharesKey() {
		u.t.Errorf("says to merge a kit with no key in common:\n%s", said)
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

func (u *keyUser) repair(said string) {
	u.t.Helper()
	number, err := strconv.Atoi(damagedLine.FindStringSubmatch(said)[1])
	if err != nil {
		u.t.Fatalf("line number: %v", err)
	}
	content := u.keyFileContent()
	u.kept = append(u.kept, content)
	lines := strings.Split(content, "\n")
	damaged := strings.TrimSpace(lines[number-1])
	whole := keyLines(u.kit)
	if i := slices.IndexFunc(whole, func(line string) bool { return strings.HasPrefix(line, damaged) }); i >= 0 {
		lines[number-1] = whole[i]
	} else {
		lines = slices.Delete(lines, number-1, number)
	}
	u.writeKeys(u.keyPath, strings.Join(lines, "\n"))
}

func (u *keyUser) copyIn(lacking []string) {
	u.t.Helper()
	var found []string
	for _, line := range keyLines(u.kit) {
		k, err := keys.Parse([]byte(line))
		if err == nil && slices.Contains(lacking, k.Fingerprints()[0]) {
			found = append(found, line)
		}
	}
	if len(found) == 0 {
		u.saveNewKit()
		return
	}
	u.merge(found)
}

// merge copies lines into the key file, in the order the keys were created.
func (u *keyUser) merge(lines []string) {
	u.t.Helper()
	all := append(keyLines(u.keyFileContent()), lines...)
	var names []byte
	for _, name := range []byte(poolOrder) {
		if slices.Contains(all, u.pool[name]) {
			names = append(names, name)
		}
	}
	u.writeKeys(u.keyPath, u.pool.file(string(names)))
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
		u.t.Fatalf("key new: %v", err)
	}
	u.sound(out)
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
		wantContains(u.t, said, "Without them, nothing encrypted so far can be opened", "the kit or a copy of the key file")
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
	for _, gone := range before.Lacking(held) {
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
					u.kitOfOtherKeys()
					u.finish()
				})
			}
		}
	}
}

// A kit with every recorded key only needs to be saved; one that lacks some is
// answered the same way whether it lacks one or all.
func TestKeyCheckWithNoKeyFileAsksForTheKit(t *testing.T) {
	useFakeTerminal(t)
	pool := newKeyPool(t)
	indexes := databases(t, pool)
	for kit, lacking := range map[string]string{"AB": "", "A": "B", "Y": "AB"} {
		u := newKeyUser(t, pool, keyFileStates["missing"], indexes["same"], kit)
		said, err := u.check(u.kit)
		if err == nil {
			t.Fatalf("key check succeeded:\n%s", said)
		}
		want := "there is no key file to compare with: save the kit as " + u.keyPath
		if lacking != "" {
			want = "there is no key file to compare with: the kit lacks " + status.KeyNames(pool.prints(lacking)) +
				", which a kit check recorded: look for a copy that holds it. If there is none, save the kit as " + u.keyPath
		}
		if !bytes.HasPrefix([]byte(err.Error()), []byte(want)) {
			t.Errorf("kit %s: %v, want %q", kit, err, want)
		}
	}
}
