// Package sqlitefilestest runs programs which have a SQLite database open, each in
// a process of its own: a process is told nothing about its own locks.
package sqlitefilestest

import (
	"bufio"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

const databaseVariable = "SQUIRREL_TEST_DATABASE"

// A test binary which Open started serves as the program.
func init() {
	if path := os.Getenv(databaseVariable); path != "" {
		serve(path)
		os.Exit(0)
	}
}

// serve runs each statement it reads on one connection, and answers with the
// first column of what the statement returns.
func serve(path string) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		os.Exit(1)
	}
	db.SetMaxOpenConns(1)
	fmt.Println("ready")
	for lines := bufio.NewScanner(os.Stdin); lines.Scan(); {
		values, err := column(db, lines.Text())
		if err != nil {
			fmt.Printf("error: %v\n", err)
			continue
		}
		fmt.Println(strings.Join(values, ","))
	}
	_ = db.Close()
}

func column(db *sql.DB, query string) ([]string, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var values []string
	for rows.Next() {
		var value string
		into := []any{&value}
		for range columns[1:] {
			into = append(into, new(any))
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// Program has a database open until it is closed or killed, at the latest when the
// test ends.
type Program struct {
	t       testing.TB
	process *exec.Cmd
	in      io.WriteCloser
	out     *bufio.Scanner
}

// Open starts a program on the database at path. It reads and locks nothing before
// its first statement.
func Open(t testing.TB, path string) *Program {
	t.Helper()
	p := &Program{t: t, process: exec.Command(os.Args[0])}
	p.process.Env = append(os.Environ(), databaseVariable+"="+path)
	in, err := p.process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := p.process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p.in, p.out = in, bufio.NewScanner(out)
	if err := p.process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Kill)
	p.answer()
	return p
}

func (p *Program) answer() string {
	p.t.Helper()
	if !p.out.Scan() {
		p.t.Fatalf("the program on the database is gone: %v", p.out.Err())
	}
	return p.out.Text()
}

// Try runs a statement and returns what it returns, or "error: …".
func (p *Program) Try(query string) string {
	p.t.Helper()
	if _, err := fmt.Fprintln(p.in, query); err != nil {
		p.t.Fatal(err)
	}
	return p.answer()
}

// Run runs the statements, none of which may fail, and returns what the last one
// returns.
func (p *Program) Run(queries ...string) (last string) {
	p.t.Helper()
	for _, query := range queries {
		if last = p.Try(query); strings.HasPrefix(last, "error: ") {
			p.t.Fatalf("%s: %s", query, last)
		}
	}
	return last
}

// Close ends the program in order, which closes its database.
func (p *Program) Close() {
	p.t.Helper()
	_ = p.in.Close()
	if err := p.process.Wait(); err != nil {
		p.t.Fatal(err)
	}
}

// Kill ends the program without a chance to close its database.
func (p *Program) Kill() {
	_ = p.process.Process.Kill()
	_ = p.process.Wait()
}

// Make creates the database at path in the journal mode, with a table r which
// holds the rows.
func Make(t testing.TB, path, mode string, rows ...string) {
	t.Helper()
	p := Open(t, path)
	p.Run("pragma journal_mode="+mode, "create table r(t text)")
	for _, row := range rows {
		p.Run("insert into r values('" + row + "')")
	}
	p.Close()
}

// Rows are the rows of a whole database at path, and else it fails the test. It
// looks at a copy, with the -wal and -journal files, and so leaves them be.
func Rows(t testing.TB, path string) []string {
	t.Helper()
	copied := filepath.Join(t.TempDir(), "copy.db")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		body, err := os.ReadFile(path + suffix)
		if err != nil && suffix == "" {
			t.Fatal(err)
		}
		if err == nil {
			if err := os.WriteFile(copied+suffix, body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	p := Open(t, copied)
	defer p.Close()
	if check := p.Try("pragma integrity_check"); check != "ok" {
		t.Fatalf("%s is broken: %s", path, check)
	}
	rows := strings.Split(p.Run("select t from r order by t"), ",")
	return slices.DeleteFunc(rows, func(row string) bool { return row == "" })
}
