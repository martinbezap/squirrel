package status

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/store"
)

// kitCheckEvery is how old the last kit check gets before status asks for one.
const kitCheckEvery = 30 * 24 * time.Hour

const runKeyCheck = "run `squirrel key check`"

// KeyFile is the key file on disk as it was read.
type KeyFile struct {
	Path string
	// Content is what the file holds, secret keys included. It is nil when
	// there is no file or it can't be read.
	Content []byte
	// Fingerprints names its keys, oldest first. It is empty unless the whole
	// file parses.
	Fingerprints []string
	// Parsed is the parsed file, nil unless the whole file parses.
	Parsed *keys.File
	// OthersCanRead is true when other users can read the file.
	OthersCanRead bool
	err           error
	unreadable    bool
}

// InspectKeyFile reads the key file at path.
func InspectKeyFile(path string) KeyFile {
	k := KeyFile{Path: path}
	info, err := os.Stat(path)
	if err == nil {
		// Windows reports every file as readable by all.
		k.OthersCanRead = runtime.GOOS != "windows" && info.Mode().Perm()&0o044 != 0
		k.Content, err = os.ReadFile(path)
	}
	target, linkErr := os.Readlink(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && linkErr == nil:
		k.err, k.unreadable = fmt.Errorf("key file %s: it links to %s, which is not there", path, target), true
	case errors.Is(err, fs.ErrNotExist):
		k.err = keys.ErrNoKey
	case err != nil:
		k.err, k.unreadable = fmt.Errorf("key file %s: %w", path, err), true
	default:
		if k.Parsed, err = keys.Parse(k.Content); err != nil {
			k.err = fmt.Errorf("key file %s: %w", path, err)
		} else {
			k.Fingerprints = k.Parsed.Fingerprints()
		}
	}
	return k
}

// NoKey reports that there is no key file, or one that is blank but for
// comments.
func (k KeyFile) NoKey() bool { return errors.Is(k.err, keys.ErrNoKey) }

// Trouble is the line about a key file that can't be read or parsed, or "".
func (k KeyFile) Trouble() string {
	switch {
	case k.err == nil || k.NoKey():
		return ""
	case k.unreadable:
		return fmt.Sprintf("%v: make the file readable, or connect the disk it lies on", k.err)
	}
	return fmt.Sprintf("%v: keep a copy of the file outside every volume. A key is one line, without quotes, in a plain text file (not UTF-16): correct the named line, from your recovery kit if you have it, and take that line alone out only if it can't be corrected. Then %s", k.err, runKeyCheck)
}

// LackingLine is the line about keys that check recorded and the key file
// doesn't hold, or "".
func (k KeyFile) LackingLine(check store.KitCheck) string {
	lacking := check.Lacking(k.Fingerprints)
	switch {
	case len(lacking) == 0:
		return ""
	case k.NoKey():
		return fmt.Sprintf("there is no key at %s, and a kit check recorded %s: save your recovery kit there, then %s",
			k.Path, KeyNames(lacking), runKeyCheck)
	}
	return fmt.Sprintf("the key file %s lacks %s, which a kit check recorded: copy what is missing in from a kit that holds it, each line to its place. If no copy holds it, save the key file as a new kit and %s, which records it as lost",
		k.Path, KeyNames(lacking), runKeyCheck)
}

// NoKeyLine is the line about a missing or blank key file when no kit check
// recorded a key.
func (k KeyFile) NoKeyLine() string {
	return fmt.Sprintf("there is no key at %s: save your recovery kit there, or for a first setup run `squirrel key new`", k.Path)
}

// ReadableWarning is the line about a key file other users can read, or "".
func (k KeyFile) ReadableWarning() string {
	if !k.OthersCanRead {
		return ""
	}
	return fmt.Sprintf("other users can read the key file %s: run `chmod 600` on it", k.Path)
}

// Keys is what status says about this node's key file and its recovery kit.
type Keys struct {
	// Warnings are states of the key file that make the report amber.
	Warnings []string
	// Reminder asks for a kit check, or for the key file itself, or is "". It
	// changes no level.
	Reminder string
}

// EncryptedDestinations names the destinations of cfg that squirrel encrypts.
func EncryptedDestinations(cfg *config.Config) []string {
	var names []string
	for name, d := range cfg.Destinations {
		if d.Encrypted {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// KitRefusal is the offload.KitRefusal of the key file at path: status's line
// for its state, ending in `squirrel key check`. The age of the check plays no
// role.
func KitRefusal(path string, check store.KitCheck) string {
	file := InspectKeyFile(path)
	line := file.Trouble()
	if line == "" {
		line = file.LackingLine(check)
	}
	if line == "" && file.NoKey() {
		line = file.NoKeyLine()
	}
	if line == "" {
		return kitCheckReminder(check, file.Fingerprints, time.Unix(0, check.AtNs))
	}
	if !strings.Contains(line, runKeyCheck) {
		line += "; then " + runKeyCheck
	}
	return line
}

func buildKeys(ctx context.Context, s *store.Store, cfg *config.Config, now time.Time) (Keys, error) {
	file := InspectKeyFile(keys.Path(cfg.Path))
	encrypted := len(EncryptedDestinations(cfg)) > 0
	if file.NoKey() && !encrypted {
		return Keys{}, nil
	}
	check, err := s.LatestKitCheck(ctx)
	if err != nil {
		return Keys{}, err
	}

	var k Keys
	if w := file.ReadableWarning(); w != "" {
		k.Warnings = append(k.Warnings, w)
	}
	trouble, lacking := file.Trouble(), file.LackingLine(check)
	switch {
	case trouble != "":
		k.Warnings = append(k.Warnings, trouble)
	case lacking != "":
		k.Warnings = append(k.Warnings, lacking)
	case file.NoKey():
		k.Reminder = file.NoKeyLine()
	case encrypted:
		k.Reminder = kitCheckReminder(check, file.Fingerprints, now)
	}
	return k, nil
}

func kitCheckReminder(check store.KitCheck, held []string, now time.Time) string {
	if check.AtNs == 0 {
		return "kit check due (last: never): " + runKeyCheck
	}
	age := now.Sub(time.Unix(0, check.AtNs))
	switch {
	case age > kitCheckEvery:
		return fmt.Sprintf("kit check due (last: %d days ago): %s", int(age.Hours()/24), runKeyCheck)
	case slices.ContainsFunc(held, func(key string) bool { return !slices.Contains(check.Fingerprints, key) }):
		return "kit check due (the key file holds a key no check has seen): " + runKeyCheck
	}
	return ""
}

// KeyNames renders key fingerprints for a message: "key a" or "keys a, b".
func KeyNames(fingerprints []string) string {
	if len(fingerprints) == 1 {
		return "key " + fingerprints[0]
	}
	return "keys " + strings.Join(fingerprints, ", ")
}
