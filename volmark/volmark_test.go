package volmark

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadMissingReturnsSentinel(t *testing.T) {
	root := t.TempDir()
	_, err := Read(root)
	if !errors.Is(err, ErrMissing) {
		t.Fatalf("Read on empty dir: want ErrMissing, got %v", err)
	}
}

func TestWriteThenReadRoundTrip(t *testing.T) {
	root := t.TempDir()
	want := Marker{Volume: "pics", Node: "laptop", CreatedAt: "2026-05-22T15:00:00Z", LastOffload: []Run{{ID: 7, StartedAtNs: 12}, {ID: 9, StartedAtNs: 30}}}
	if err := Write(root, want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := Read(root)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.Volume != want.Volume || got.Node != want.Node || got.CreatedAt != want.CreatedAt || !slices.Equal(got.LastOffload, want.LastOffload) {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", got, want)
	}
}

// TestWriteReplacesALeftover: the file a killed write leaves at TempName is
// replaced, and a link there is replaced itself, leaving its target alone.
func TestWriteReplacesALeftover(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "keep.txt")
	if err := os.WriteFile(outside, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, leave := range map[string]func(tmp string) error{
		"half written": func(tmp string) error { return os.WriteFile(tmp, []byte(`{"vol`), 0o600) },
		"link":         func(tmp string) error { return os.Symlink(outside, tmp) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := leave(filepath.Join(root, TempName)); err != nil {
				t.Fatal(err)
			}
			if err := Write(root, Marker{Volume: "pics"}); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := Validate(root, "pics"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(root, TempName)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("leftover still there (err=%v)", err)
			}
			if got, err := os.ReadFile(outside); err != nil || string(got) != "keep me" {
				t.Errorf("file outside = %q, %v; want it untouched", got, err)
			}
		})
	}
}

func TestWriteRefusesEmptyVolume(t *testing.T) {
	root := t.TempDir()
	if err := Write(root, Marker{}); err == nil {
		t.Fatalf("Write with empty Volume should error")
	}
}

func TestWriteRefusesMissingRoot(t *testing.T) {
	if err := Write("/nonexistent/path/that/cannot/exist", Marker{Volume: "x"}); err == nil {
		t.Fatalf("Write to missing root should error")
	}
}

func TestReadRejectsCorruptJSON(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(Path(root), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(root); err == nil {
		t.Fatalf("Read of corrupt marker should error")
	}
}

func TestReadRejectsEmptyVolumeField(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(Path(root), []byte(`{"volume":""}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Read(root)
	if err == nil || !strings.Contains(err.Error(), "missing volume field") {
		t.Fatalf("Read of empty-volume marker: want missing-volume error, got %v", err)
	}
}

func TestValidateMatch(t *testing.T) {
	root := t.TempDir()
	if err := Write(root, Marker{Volume: "pics"}); err != nil {
		t.Fatal(err)
	}
	if err := Validate(root, "pics"); err != nil {
		t.Fatalf("Validate match: %v", err)
	}
}

func TestValidateMismatchReturnsTypedError(t *testing.T) {
	root := t.TempDir()
	if err := Write(root, Marker{Volume: "pics"}); err != nil {
		t.Fatal(err)
	}
	err := Validate(root, "video")
	if err == nil {
		t.Fatalf("Validate mismatch should error")
	}
	var mismatch *ErrMismatch
	if !errors.As(err, &mismatch) {
		t.Fatalf("err type = %T, want *ErrMismatch", err)
	}
	if mismatch.Expected != "video" || mismatch.Found != "pics" {
		t.Fatalf("mismatch fields = %+v, want Expected=video Found=pics", mismatch)
	}
}

func TestValidateMissingPropagatesSentinel(t *testing.T) {
	root := t.TempDir()
	if err := Validate(root, "pics"); !errors.Is(err, ErrMissing) {
		t.Fatalf("Validate on empty dir: want ErrMissing, got %v", err)
	}
}

func TestWriteAtomicReplacesExisting(t *testing.T) {
	root := t.TempDir()
	if err := Write(root, Marker{Volume: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := Write(root, Marker{Volume: "new"}); err != nil {
		t.Fatal(err)
	}
	m, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if m.Volume != "new" {
		t.Fatalf("Volume = %q, want %q", m.Volume, "new")
	}
	// No tempfile leak after overwrite.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != "" && e.Name() != MarkerName {
			t.Fatalf("stale tempfile %q in root after Write", e.Name())
		}
	}
}

func TestMovedErrorCommandLinksTheOldPath(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old disk", "photos")
	moved := filepath.Join(dir, "new disk", "Ana's $HOME photos")
	for _, d := range []string{filepath.Dir(old), moved} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	message := MovedError("photos", old, moved).Error()
	_, command, found := strings.Cut(message, "`ln ")
	if !found {
		t.Fatalf("no ln command in %q", message)
	}
	out, err := exec.Command("sh", "-c", "ln "+strings.TrimSuffix(command, "`")).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", command, err, out)
	}
	got, err := filepath.EvalSymlinks(old)
	if err != nil {
		t.Fatalf("the old path leads nowhere: %v", err)
	}
	if want, _ := filepath.EvalSymlinks(moved); got != want {
		t.Fatalf("the old path leads to %q, want %q", got, want)
	}
}
