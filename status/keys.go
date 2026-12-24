package status

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/offload"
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

// NoKitHoldsIt is the way on when a key that stored files need is in no kit.
const NoKitHoldsIt = "if no kit holds it, declare a new destination under a new name with a new, empty root, sync to it with `--init`, and restore offloaded files before you remove the old one"

// KeyRefusal reads the key file at path and the last kit check, and returns
// the offload.KeyRefusal that answers from them. The age of the check plays no
// role.
func KeyRefusal(ctx context.Context, s *store.Store, path string) (offload.KeyRefusal, error) {
	check, err := s.LatestKitCheck(ctx)
	if err != nil {
		return nil, err
	}
	return keyRefusal(InspectKeyFile(path), check), nil
}

func keyRefusal(file KeyFile, check store.KitCheck) offload.KeyRefusal {
	return func(needed []string) (string, string) {
		lacked := without(needed, file.Fingerprints)
		unchecked := without(needed, check.Fingerprints)
		switch {
		case len(lacked) > 0:
			holder := "the key file lacks"
			if len(without(lacked, unchecked)) == 0 {
				holder = "neither the key file nor the last kit check holds"
			}
			return fmt.Sprintf("needs %s, which %s", KeyNames(lacked), holder), file.wayBack()
		case len(unchecked) > 0:
			return fmt.Sprintf("needs %s, which the last kit check lacks", KeyNames(unchecked)), runKeyCheck
		}
		return "", ""
	}
}

// wayBack is how a key that the key file lacks gets back into it, or what to
// do without it.
func (k KeyFile) wayBack() string {
	restore := fmt.Sprintf("copy what is missing into %s from a kit that holds it", k.Path)
	switch {
	case k.Trouble() != "":
		restore = k.Trouble()
	case k.NoKey():
		restore = fmt.Sprintf("there is no key at %s: save your recovery kit there", k.Path)
	}
	if !strings.Contains(restore, runKeyCheck) {
		restore += ", then " + runKeyCheck
	}
	return restore + ". " + strings.ToUpper(NoKitHoldsIt[:1]) + NoKitHoldsIt[1:]
}

// without returns the fingerprints of all that are not among held.
func without(all, held []string) []string {
	return slices.DeleteFunc(slices.Clone(all), func(fingerprint string) bool { return slices.Contains(held, fingerprint) })
}

// lostKeyWarnings is one line per destination whose stored files need a key
// that neither the key file nor the last kit check holds.
func (k KeyFile) lostKeyWarnings(check store.KitCheck, uploads []store.KeyedUploads) []string {
	held := slices.Concat(k.Fingerprints, check.Fingerprints)
	records := map[string]int{}
	lost := map[string][]string{}
	for _, u := range uploads {
		if missing := without(u.Fingerprints, held); len(missing) > 0 {
			records[u.Destination] += u.Records
			lost[u.Destination] = append(lost[u.Destination], missing...)
		}
	}
	var warnings []string
	for _, destination := range slices.Sorted(maps.Keys(records)) {
		slices.Sort(lost[destination])
		warnings = append(warnings, fmt.Sprintf("%d file(s) or pack(s) on %q need %s, which neither the key file nor the last kit check holds: %s",
			records[destination], destination, KeyNames(slices.Compact(lost[destination])), k.wayBack()))
	}
	return warnings
}

// buildKeys reads the key file and the last kit check, and returns what status
// says about them and the refusal that every volume's readiness asks.
func buildKeys(ctx context.Context, s *store.Store, cfg *config.Config, now time.Time) (Keys, offload.KeyRefusal, error) {
	file := InspectKeyFile(keys.Path(cfg.Path))
	check, err := s.LatestKitCheck(ctx)
	if err != nil {
		return Keys{}, nil, err
	}
	uploads, err := s.CountKeyedUploads(ctx)
	if err != nil {
		return Keys{}, nil, err
	}
	uploads = slices.DeleteFunc(uploads, func(u store.KeyedUploads) bool { return cfg.Destinations[u.Destination] == nil })
	encrypted := len(EncryptedDestinations(cfg)) > 0
	refusal := keyRefusal(file, check)
	if file.NoKey() && !encrypted && len(uploads) == 0 {
		return Keys{}, refusal, nil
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
	k.Warnings = append(k.Warnings, file.lostKeyWarnings(check, uploads)...)
	return k, refusal, nil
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
