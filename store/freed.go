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

// FreedFile is a file an index records as offloaded.
type FreedFile struct {
	Volume     string
	VolumePath string
	Path       string
}

// forgottenFreedFiles lists the offloaded files of main that next keeps no
// track of. Its parameters are the JSON array of the volumes about to be
// restored and the destination they come from.
var forgottenFreedFiles = `
	SELECT v.name, v.path, ` + pathFromFolderAndName + `
	FROM main.files f
	JOIN main.folders fo ON fo.id = f.folder_id
	JOIN main.volumes v ON v.id = fo.volume_id
	JOIN main.contents c ON c.id = f.content_id
	WHERE f.status = 'offloaded' AND NOT EXISTS (
		SELECT 1 FROM next.files nf
		JOIN next.folders nfo ON nfo.id = nf.folder_id
		JOIN next.volumes nv ON nv.id = nfo.volume_id
		JOIN next.contents nc ON nc.id = nf.content_id
		WHERE nv.name = v.name AND nfo.path = fo.path AND nf.name = f.name AND nc.blake3 = c.blake3
		  AND (nf.status = 'offloaded'
		       OR nf.status = 'present' AND v.name IN (SELECT value FROM json_each(?1))
		          AND ` + uploadRecorded("next", "nf.content_id", "?2") + `))
	ORDER BY v.name, fo.path, f.name`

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
	if _, err := db.ExecContext(ctx, `ATTACH DATABASE ? AS next`, nextDSN); err != nil {
		return nil, fmt.Errorf("attach %s: %w", next, err)
	}
	scan := func(row rowScanner) (f FreedFile, err error) {
		err = row.Scan(&f.Volume, &f.VolumePath, &f.Path)
		return f, err
	}
	return queryRows(ctx, db, forgottenFreedFiles, scan, string(restoredJSON), from)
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
