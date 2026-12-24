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

// KeyFile is the state of a key file on disk. It holds no key.
type KeyFile struct {
	Path string
	// Missing is true when there is no file at Path.
	Missing bool
	// Err is why a file that is there can't be read as a key file.
	Err error
	// unreadable is true when the file's content can't be read at all.
	unreadable bool
	// holdsKey is true when a damaged file still has a key that can be read.
	holdsKey bool
	// Fingerprints names its keys, oldest first. It is empty when Missing or
	// Err is set.
	Fingerprints []string
	// OthersCanRead is true when other users can read the file.
	OthersCanRead bool
}

// InspectKeyFile reads the state of the key file at path.
func InspectKeyFile(path string) KeyFile {
	k := KeyFile{Path: path}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		k.Missing = true
		return k
	}
	if err != nil {
		k.Err, k.unreadable = fmt.Errorf("key file %s: %w", path, err), true
		return k
	}
	// Windows reports every file as readable by all.
	k.OthersCanRead = runtime.GOOS != "windows" && info.Mode().Perm()&0o044 != 0
	content, err := os.ReadFile(path)
	if err != nil {
		k.Err, k.unreadable = fmt.Errorf("read key file: %w", err), true
		return k
	}
	f, err := keys.Parse(content)
	if err != nil {
		k.Err, k.holdsKey = fmt.Errorf("key file %s: %w", path, err), holdsAKey(content)
		return k
	}
	k.Fingerprints = f.Fingerprints()
	return k
}

// holdsAKey reports whether any key in content can be read, wherever it sits: a
// joined line or a comment keeps its keys.
func holdsAKey(content []byte) bool {
	const prefix = "AGE-SECRET-KEY-"
	spaced := strings.ReplaceAll(string(content), prefix, " "+prefix)
	return slices.ContainsFunc(strings.Fields(spaced), func(word string) bool {
		_, err := keys.Parse([]byte(word))
		return err == nil
	})
}

// NoKey reports that there is no file, or one that holds no key: writing a key
// file there loses nothing.
func (k KeyFile) NoKey() bool { return k.Missing || errors.Is(k.Err, keys.ErrNoKey) }

// Trouble is the line about a key file that is there and gives no keys, or "".
// It advises moving the file aside only when no key in it can be read.
func (k KeyFile) Trouble() string {
	switch {
	case k.Err == nil:
		return ""
	case errors.Is(k.Err, keys.ErrNoKey):
		return fmt.Sprintf("%v: save your recovery kit as that file, or for a first setup run `squirrel key new`", k.Err)
	case k.unreadable:
		return fmt.Sprintf("%v: make the file readable", k.Err)
	case k.holdsKey:
		return fmt.Sprintf("%v: keep a copy of the file, correct that line from your recovery kit or take only that line out, then %s", k.Err, runKeyCheck)
	}
	return fmt.Sprintf("%v: correct the file from your recovery kit. If there is no kit, move the file aside, then %s", k.Err, runKeyCheck)
}

// ReadableWarning is the line about a key file other users can read, or "".
func (k KeyFile) ReadableWarning() string {
	if !k.OthersCanRead {
		return ""
	}
	return fmt.Sprintf("other users can read the key file %s: run `chmod 600` on it", k.Path)
}

// VolumeWarning is the line about a key file that lies, or would lie, in a
// volume of cfg, or "".
func (k KeyFile) VolumeWarning(cfg *config.Config) string {
	v := cfg.VolumeHolding(k.Path)
	if v == nil {
		return ""
	}
	exposed := ""
	if !k.Missing {
		exposed = ". Its key may already be on that volume's destinations"
	}
	return fmt.Sprintf("the key file %s lies in volume %q, which would copy it: move the config, and any key file beside it, out of every volume, and name the config with --config or SQUIRREL_CONFIG%s",
		k.Path, v.Name, exposed)
}

// Keys is what status says about this node's key file and its recovery kit.
type Keys struct {
	// Warnings are states of the key file that make the report amber.
	Warnings []string
	// Reminder asks for a kit check, or for the key file itself, or is "". It
	// changes no level.
	Reminder string
}

// HasEncryptedDestination reports whether cfg declares a destination squirrel
// encrypts.
func HasEncryptedDestination(cfg *config.Config) bool {
	for _, d := range cfg.Destinations {
		if d.Encrypted {
			return true
		}
	}
	return false
}

// buildKeys is empty for a config that has neither an encrypted destination nor
// a key file.
func buildKeys(ctx context.Context, s *store.Store, cfg *config.Config, now time.Time) (Keys, error) {
	file := InspectKeyFile(keys.Path(cfg.Path))
	encrypted := HasEncryptedDestination(cfg)
	if file.Missing && !encrypted {
		return Keys{}, nil
	}
	if w := file.VolumeWarning(cfg); w != "" {
		return Keys{Warnings: []string{w}}, nil
	}
	check, err := s.LatestKitCheck(ctx)
	checked := err == nil
	if err != nil && !store.IsNotFound(err) {
		return Keys{}, err
	}

	var k Keys
	if w := file.ReadableWarning(); w != "" {
		k.Warnings = append(k.Warnings, w)
	}
	lost := check.Lacking(file.Fingerprints)
	foreign := ForeignKeyWarning(file.Path, file.Fingerprints, check)
	switch {
	case file.Err != nil:
		k.Warnings = append(k.Warnings, file.Trouble())
	case foreign != "":
		k.Warnings = append(k.Warnings, foreign)
	case file.Missing && len(lost) > 0:
		k.Warnings = append(k.Warnings, fmt.Sprintf("there is no key file at %s, and a kit check recorded %s: save your recovery kit there, then %s",
			file.Path, KeyNames(lost), runKeyCheck))
	case len(lost) > 0:
		k.Warnings = append(k.Warnings, fmt.Sprintf("the key file %s lacks %s, which a kit check recorded: copy it back from your recovery kit to its place, then %s",
			file.Path, KeyNames(lost), runKeyCheck))
	case file.Missing:
		k.Reminder = fmt.Sprintf("no key file at %s: save your recovery kit there, or for a first setup run `squirrel key new`", file.Path)
	case encrypted:
		k.Reminder = kitCheckReminder(check, checked, file.Fingerprints, now)
	}
	return k, nil
}

// kitCheckReminder asks for a kit check when the last one is too old, or when
// the key file holds a key it did not see.
func kitCheckReminder(check store.KitCheck, checked bool, held []string, now time.Time) string {
	if !checked {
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

// ForeignKeyWarning is the line about a key file whose keys, held, include none
// of those the check recorded, or "".
func ForeignKeyWarning(path string, held []string, check store.KitCheck) string {
	if len(held) == 0 || len(check.Fingerprints) == 0 || len(check.Lacking(held)) < len(check.Fingerprints) {
		return ""
	}
	return fmt.Sprintf("the key file %s holds none of the keys a kit check recorded (%s): it is another machine's or an outdated one. Move it aside, save your recovery kit there, then %s",
		path, KeyNames(check.Fingerprints), runKeyCheck)
}

// KeyNames renders key fingerprints for a message: "key a" or "keys a, b".
func KeyNames(fingerprints []string) string {
	if len(fingerprints) == 1 {
		return "key " + fingerprints[0]
	}
	return "keys " + strings.Join(fingerprints, ", ")
}
