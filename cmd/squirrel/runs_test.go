package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// TestTruncateErrorRuneAware guards against slicing a multibyte UTF-8 rune
// in half when an error message exceeds the column budget — that would
// embed an invalid rune in the output that some terminals render as the
// replacement character. Cut on a rune boundary instead.
func TestTruncateErrorRuneAware(t *testing.T) {
	// 70 copies of the 3-byte é → 210 bytes, 70 runes. The byte-slicing
	// implementation would land mid-rune; the rune-aware one must produce
	// only valid UTF-8.
	long := strings.Repeat("é", 70)
	got := truncateError(sql.NullString{String: long, Valid: true})
	if !utf8.ValidString(got) {
		t.Fatalf("truncated output is not valid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("expected ellipsis suffix, got %q", got)
	}
	if utf8.RuneCountInString(got) > 60 {
		t.Fatalf("output has %d runes, want ≤ 60", utf8.RuneCountInString(got))
	}

	// Below the limit: returned verbatim, no ellipsis.
	short := "boom"
	if g := truncateError(sql.NullString{String: short, Valid: true}); g != short {
		t.Fatalf("short message changed: %q → %q", short, g)
	}

	// NULL → empty.
	if g := truncateError(sql.NullString{}); g != "" {
		t.Fatalf("NULL string rendered as %q, want empty", g)
	}
}

func TestCLIRunsListsRecentFirst(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "a.txt"), "hello")
	f := writeConfigFor(t, map[string]string{"src": src})

	runCLI(t, "--config", f.configPath, "index", "src")
	runCLI(t, "--config", f.configPath, "index", "src")

	out := runCLI(t, "--config", f.configPath, "runs")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines (1 header + N rows), want 3:\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "ID") || !strings.Contains(lines[0], "STATUS") {
		t.Fatalf("header missing expected columns: %q", lines[0])
	}
	// Most-recent first: id of the second run > id of the first run.
	firstID, secondID := firstColumn(t, lines[1]), firstColumn(t, lines[2])
	if firstID <= secondID {
		t.Fatalf("rows not in DESC order: first row id=%d, second row id=%d", firstID, secondID)
	}
	for _, line := range lines[1:] {
		if !strings.Contains(line, "index") {
			t.Fatalf("row missing kind=index: %q", line)
		}
		if !strings.Contains(line, "success") {
			t.Fatalf("row missing status=success: %q", line)
		}
	}
}

func TestCLIRunsVolumeFilter(t *testing.T) {
	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "a")
	dirB := filepath.Join(tmp, "b")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(d, "f.txt"), "content")
	}
	f := writeConfigFor(t, map[string]string{"a": dirA, "b": dirB})
	runCLI(t, "--config", f.configPath, "index", "a")
	runCLI(t, "--config", f.configPath, "index", "b")
	runCLI(t, "--config", f.configPath, "index", "a")

	out := runCLI(t, "--config", f.configPath, "runs", "--volume", "a")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 2 runs for volume a, got lines:\n%s", out)
	}
	// Volume is the 3rd whitespace-separated column (ID, KIND, VOLUME, …).
	const volumeColumn = 2
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) <= volumeColumn || fields[volumeColumn] != "a" {
			t.Fatalf("row volume column = %q, want \"a\": full line %q", fields, line)
		}
	}
}

func TestCLIRunsLimit(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "a.txt"), "hello")
	f := writeConfigFor(t, map[string]string{"src": src})
	for range 5 {
		runCLI(t, "--config", f.configPath, "index", "src")
	}

	out := runCLI(t, "--config", f.configPath, "runs", "--limit", "2")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	const wantLines = 3 // header + 2 capped rows
	if len(lines) != wantLines {
		t.Fatalf("--limit 2 produced %d lines, want %d:\n%s", len(lines), wantLines, out)
	}
}

func TestCLIRunsUnknownVolume(t *testing.T) {
	// Open the DB once via an index command so the schema exists.
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "a.txt"), "hello")
	f := writeConfigFor(t, map[string]string{"src": src})
	runCLI(t, "--config", f.configPath, "index", "src")

	_, err := runCLIExpectErr(t, "--config", f.configPath, "runs", "--volume", "no-such-volume")
	if !strings.Contains(err.Error(), "no volume named") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// firstColumn returns the integer in the first tab-separated column of a
// runs row. Tabwriter pads with spaces, so we split on whitespace.
func firstColumn(t *testing.T, line string) int64 {
	t.Helper()
	fields := strings.Fields(line)
	if len(fields) == 0 {
		t.Fatalf("empty row")
	}
	var n int64
	for _, c := range fields[0] {
		if c < '0' || c > '9' {
			t.Fatalf("first column %q not numeric (full line: %q)", fields[0], line)
		}
		n = n*10 + int64(c-'0')
	}
	return n
}

// TestRunsKeepsNamingTheBackupTheIndexCameFrom: the line stands under every
// form of the listing, also once the restore has left it.
func TestRunsKeepsNamingTheBackupTheIndexCameFrom(t *testing.T) {
	m, snapshot := syncedWithSnapshot(t)
	runs := func(flags ...string) string {
		return runCLI(t, append([]string{"--config", m.cfgPath, "runs"}, flags...)...)
	}
	if out := runs(); strings.Contains(out, "index restored") {
		t.Fatalf("runs names a restore that never happened:\n%s", out)
	}

	restored := runCLI(t, "--config", m.cfgPath, "db", "restore", snapshot)
	_, after, _ := strings.Cut(restored, "recorded the installed index as run ")
	id, _, _ := strings.Cut(after, "\n")
	want := "index restored from the backup file snapshot.db (run " + id + " on "
	runCLI(t, "--config", m.cfgPath, "sync", "docs")
	runCLI(t, "--config", m.cfgPath, "verify", "backup")

	for _, flags := range [][]string{nil, {"--limit", "1"}, {"--failed"}, {"--changes"}, {"--volume", "docs"}} {
		wantContains(t, runs(flags...), want)
	}
}

// TestRunsPrintsTheBackupNameWithoutControlCharacters: a colour code or a line
// break in the name of a backup file stays out of the terminal.
func TestRunsPrintsTheBackupNameWithoutControlCharacters(t *testing.T) {
	m, snapshot := syncedWithSnapshot(t)
	named := filepath.Join(filepath.Dir(snapshot), "copy\x1b[31m\n.db")
	if err := os.Rename(snapshot, named); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "--config", m.cfgPath, "db", "restore", named)

	wantContains(t, runCLI(t, "--config", m.cfgPath, "runs"), "index restored from the backup file copy [31m .db (run ")
}

// TestIndexRestoreLineNamesTheBackup: the line reads the note which `squirrel
// restore --whole-computer` writes, and shows any other one whole.
func TestIndexRestoreLineNamesTheBackup(t *testing.T) {
	indexRestored := func(snapshot string, takenAt time.Time) string {
		return indexSourceNote(wholeComputerPlan{
			chosen: sync.IndexSnapshot{Volume: "docs", Name: snapshot, TakenAt: takenAt},
			dest:   &config.Destination{Name: "nas"},
		})
	}
	taken := time.Date(2026, 12, 21, 23, 30, 0, 0, time.UTC)
	for _, c := range []struct{ name, note, want string }{
		{"whole-computer restore", indexRestored("index-20261221T233000Z-run-7.db", taken),
			"the backup of 21 December 2026, from nas"},
		{"whole-computer restore without a time", indexRestored("index-manual.db", time.Time{}),
			"the backup file index-manual.db, from nas"},
		{"db restore", "snapshot=squirrel-copy.db", "the backup file squirrel-copy.db"},
		{"a file name with spaces", "snapshot=my copy taken_at=2026-12-21T00:00:00Z.db",
			"the backup file my copy taken_at=2026-12-21T00:00:00Z.db"},
		{"a file name that goes on like the note of a whole-computer restore", "snapshot=copy taken_at=2026-12-21T00:00:00Z volume=a destination=b",
			"the backup file copy taken_at=2026-12-21T00:00:00Z volume=a destination=b"},
		{"a note of another shape", "copied by hand", "the backup file copied by hand"},
	} {
		if got := indexRestoreLine(t, c.note); !strings.HasPrefix(got, "index restored from "+c.want+" (run ") {
			t.Errorf("%s: line for %q = %q, want it to name %q", c.name, c.note, got, c.want)
		}
	}
}

// indexRestoreLine is the line about the index installed with note.
func indexRestoreLine(t *testing.T, note string) string {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	backup, installed := filepath.Join(dir, "backup.db"), filepath.Join(dir, "installed.db")
	s, err := store.Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Backup(ctx, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareSnapshotInstall(ctx, backup, installed, note); err != nil {
		t.Fatal(err)
	}
	restored, err := store.Open(installed)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	line, err := sync.IndexRestoreLine(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	return line
}
