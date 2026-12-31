// Package volmark reads, writes, and validates the .squirrel-volume
// marker file that sits at the root of every squirrel-managed volume
// tree (both source vol.Path and destination <root>/<volume>/).
//
// The marker is the safety gate against pointing sync or restore at
// the wrong directory: a typo in dest.Root or vol.Path silently
// targets a directory of unrelated files unless that directory carries
// the marker. Tools writing into these trees must filter the marker
// out of their transfer/comparison flows; the file is metadata, not
// payload.
package volmark

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MarkerName is the reserved filename at the root of a squirrel
// volume directory. Tools that walk these directories must skip it
// (same treatment as .squirrel-history and .squirrel-conflicts).
const MarkerName = ".squirrel-volume"

// TempName is the reserved name Write stages the marker under, beside it. A
// killed write leaves the file behind: tools that walk a volume skip it like
// the marker, and the next Write replaces it.
const TempName = MarkerName + ".tmp"

// ProbePrefix starts the name of the empty folders an offload makes for a moment.
const ProbePrefix = ".squirrel-probe-"

// Marker is the parsed contents of a .squirrel-volume file. Volume
// is the only field consulted for validation; Node and CreatedAt are
// forensic metadata so an operator inspecting the marker later can
// answer "who initialised this directory and when?"
//
// A binary-version field was considered but dropped: squirrel doesn't
// plumb a build-time version string today, and an always-empty field
// on every marker would be misleading documentation. If/when a real
// version is available, add it back here and stamp it at every Write
// call site.
type Marker struct {
	Volume    string `json:"volume"`
	Node      string `json:"node,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	// LastOffload starts with the last offload that removed a file from the folder.
	// The runs behind it are of indexes that didn't know it and took note. An index
	// which has none of them is a copy from before.
	LastOffload []Run `json:"last_offload,omitempty"`
	// UnfinishedRestore names what a restore of the whole folder reads from until
	// it ends. Meanwhile a file that isn't in the folder counts as not restored yet.
	UnfinishedRestore string `json:"unfinished_restore_from,omitempty"`
}

// Run is one run, as the index that made it has it.
type Run struct {
	ID          int64 `json:"run"`
	StartedAtNs int64 `json:"started_at_ns"`
}

// ErrMissing is returned by Read and Validate when the marker file
// is not present at the given root.
var ErrMissing = errors.New("squirrel volume marker is missing")

// ErrMismatch is returned by Validate when the marker exists but
// names a different volume than the caller expected. Expected is
// what the caller asked for; Found is what the marker carries.
type ErrMismatch struct {
	Root     string
	Expected string
	Found    string
}

func (e *ErrMismatch) Error() string {
	return fmt.Sprintf("squirrel volume marker at %s names %q, want %q", e.Root, e.Found, e.Expected)
}

// MovedError refuses a volume whose config names another folder than the index
// has for it, and says how to go on.
func MovedError(volume, indexed, configured string) error {
	return fmt.Errorf("volume %q: the index has its folder at %q, but the config says %q. Set `path` to %q again. "+
		"If the folder has moved, also make the old path a link to the new one, once the new folder exists and nothing is left at the old path: `ln -s %s %s`",
		volume, indexed, configured, indexed, ShellQuote(configured), ShellQuote(indexed))
}

// ShellQuote is s as one word of a shell command.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Path returns the absolute path of the marker file under root.
func Path(root string) string {
	return filepath.Join(root, MarkerName)
}

// Read parses the marker at root. Returns ErrMissing wrapped via
// errors.Is when the file does not exist; other I/O or parse
// failures are surfaced verbatim.
func Read(root string) (*Marker, error) {
	data, err := os.ReadFile(Path(root))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrMissing
		}
		return nil, fmt.Errorf("read marker: %w", err)
	}
	m, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w at %s", err, Path(root))
	}
	return m, nil
}

// Parse decodes marker bytes and enforces the required volume field. It
// is the format's single decoder: Read composes it with a filesystem
// read, and callers that already hold the marker bytes (for instance a
// marker fetched from a remote destination) parse them
// directly without touching the local disk.
func Parse(data []byte) (*Marker, error) {
	var m Marker
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse marker: %w", err)
	}
	if m.Volume == "" {
		return nil, errors.New("parse marker: missing volume field")
	}
	return &m, nil
}

// Marshal renders m as the canonical marker file bytes (indented JSON
// with a trailing newline). It is the format's single encoder: Write
// composes it with an atomic filesystem write, and callers writing a
// marker through another transport (to a remote root) use
// the same bytes so a remote marker is byte-identical to a local one.
func Marshal(m Marker) ([]byte, error) {
	if m.Volume == "" {
		return nil, fmt.Errorf("volmark.Marshal: volume must be non-empty")
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("volmark.Marshal: %w", err)
	}
	return append(data, '\n'), nil
}

// Write atomically writes m to <root>/.squirrel-volume through TempName and
// a rename. The root directory must already exist; missing
// intermediate directories surface as an explicit error rather than a
// silent create-on-write since the marker lives at the volume root,
// which the caller has already validated.
func Write(root string, m Marker) error {
	data, err := Marshal(m)
	if err != nil {
		return err
	}
	if _, err := os.Stat(root); err != nil {
		return fmt.Errorf("volmark.Write: stat root %s: %w", root, err)
	}
	tmpPath := filepath.Join(root, TempName)
	err = stage(tmpPath, data)
	if err == nil {
		err = os.Rename(tmpPath, Path(root))
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("volmark.Write: %w", err)
	}
	return nil
}

// stage writes data to a new file at path, in place of whatever a killed
// write left there, and flushes it.
func stage(path string, data []byte) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// UnfinishedRestore names what the unfinished restore of the folder at root
// reads from, and is empty where there is none.
func UnfinishedRestore(root string) (string, error) {
	m, err := Read(root)
	if errors.Is(err, ErrMissing) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return m.UnfinishedRestore, nil
}

// SetUnfinishedRestore records in the marker at root what the unfinished restore
// of the folder reads from. An empty from ends it.
func SetUnfinishedRestore(root, from string) error {
	m, err := Read(root)
	if err != nil || m.UnfinishedRestore == from {
		return err
	}
	m.UnfinishedRestore = from
	return Write(root, *m)
}

// UnfinishedRestoreSentence says that the restore of the volume is unfinished,
// what that holds back, and the command that finishes it.
func UnfinishedRestoreSentence(volume, from string) string {
	return fmt.Sprintf("the restore of %s is unfinished, so no file there counts as missing and no deletion is sent: "+
		"finish it with `squirrel restore %[1]s --from %[2]s --in-place`", volume, from)
}

// Validate reads the marker at root and verifies its Volume field
// matches expected. Returns ErrMissing (sentinel, errors.Is-friendly)
// or *ErrMismatch (errors.As-friendly) for the two distinguishable
// failure modes; other errors propagate verbatim.
func Validate(root, expected string) error {
	m, err := Read(root)
	if err != nil {
		return err
	}
	if m.Volume != expected {
		return &ErrMismatch{Root: root, Expected: expected, Found: m.Volume}
	}
	return nil
}
