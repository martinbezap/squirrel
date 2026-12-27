package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
)

// forgottenFreedFiles lists the offloaded files of main that next keeps no
// track of, each with whether next has other content at its path in a volume
// about to be restored. Its parameters are the JSON array of those volumes and
// the destination they come from.
var forgottenFreedFiles = `
	SELECT ` + joinedColumns + `,
	       COALESCE(nc.blake3 <> c.blake3, 0) AND v.name IN (SELECT value FROM json_each(?1))
	FROM main.files f
	JOIN main.folders fo ON fo.id = f.folder_id
	JOIN main.volumes v ON v.id = fo.volume_id
	JOIN main.contents c ON c.id = f.content_id
	LEFT JOIN next.volumes nv ON nv.name = v.name
	LEFT JOIN next.folders nfo ON nfo.volume_id = nv.id AND nfo.path = fo.path
	LEFT JOIN next.files nf ON nf.folder_id = nfo.id AND nf.name = f.name AND nf.status IN ('present', 'offloaded')
	LEFT JOIN next.contents nc ON nc.id = nf.content_id
	WHERE f.status = 'offloaded' AND NOT COALESCE(nc.blake3 = c.blake3
		AND (nf.status = 'offloaded'
		     OR v.name IN (SELECT value FROM json_each(?1)) AND ` + uploadRecorded("next", "nf.content_id", "?2") + `), 0)
	ORDER BY v.name, fo.path, f.name`

// FreedFile is an offloaded file that a new index would lose track of.
type FreedFile struct {
	FileWithVolume
	// Replaced says that the new index has other content at its path, in a
	// volume about to be restored.
	Replaced bool
}

func scanFreedFile(s rowScanner) (FreedFile, error) {
	var f FreedFile
	err := s.Scan(append(f.File.scanDests(), &f.Volume.ID, &f.Volume.Name, &f.Volume.Path, &f.Replaced)...)
	return f, err
}

// ForgottenFreedFiles returns the files the index at live records as offloaded
// that would be lost track of with the index at next in its place. next keeps
// track of one it records as offloaded too. It also does so for one that is
// about to be brought back: present in a volume of restored, and with an upload
// to from, where those volumes are restored from. A missing live index records
// none. Both indexes are only read.
func ForgottenFreedFiles(ctx context.Context, live, next string, restored []string, from string) ([]FreedFile, error) {
	if _, err := os.Stat(live); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	liveDSN, err := readOnlyDSN(live)
	if err != nil {
		return nil, err
	}
	nextDSN, err := readOnlyDSN(next)
	if err != nil {
		return nil, err
	}
	restoredJSON, err := json.Marshal(restored)
	if err != nil {
		return nil, fmt.Errorf("encode the restored volumes: %w", err)
	}
	db, err := openSQLite(liveDSN)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM main.sqlite_schema`); err != nil {
		return nil, fmt.Errorf("read %s: %w", live, err)
	}
	if _, err := db.ExecContext(ctx, `ATTACH DATABASE ? AS next`, nextDSN); err != nil {
		return nil, fmt.Errorf("attach %s: %w", next, err)
	}
	return queryRows(ctx, db, forgottenFreedFiles, scanFreedFile, string(restoredJSON), from)
}

func readOnlyDSN(path string) (string, error) {
	if err := validateDBPath(path); err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro"}
	return uri.String(), nil
}
