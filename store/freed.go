package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
)

// FreedFile is a file an index records as offloaded.
type FreedFile struct {
	Volume     string
	VolumePath string
	Path       string
}

// forgottenFreedFiles lists the offloaded files of main, each with the status
// next has for the same volume name, path and content, "" for none.
const forgottenFreedFiles = `
	SELECT v.name, v.path, ` + pathFromFolderAndName + `, COALESCE((
		SELECT nf.status FROM next.files nf
		JOIN next.folders nfo ON nfo.id = nf.folder_id
		JOIN next.volumes nv ON nv.id = nfo.volume_id
		JOIN next.contents nc ON nc.id = nf.content_id
		WHERE nv.name = v.name AND nfo.path = fo.path AND nf.name = f.name AND nc.blake3 = c.blake3), '')
	FROM main.files f
	JOIN main.folders fo ON fo.id = f.folder_id
	JOIN main.volumes v ON v.id = fo.volume_id
	JOIN main.contents c ON c.id = f.content_id
	WHERE f.status = 'offloaded'
	ORDER BY v.name, fo.path, f.name`

// ForgottenFreedFiles returns the files the index at live records as offloaded
// that would be lost track of with the index at next in its place. next keeps
// track of one it records as offloaded too, and of one it records as present in
// a volume of restored, whose files are about to be brought back. A missing
// live index records none. Both indexes are only read.
func ForgottenFreedFiles(ctx context.Context, live, next string, restored []string) ([]FreedFile, error) {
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
	db, err := openSQLite(liveDSN)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `ATTACH DATABASE ? AS next`, nextDSN); err != nil {
		return nil, fmt.Errorf("attach %s: %w", next, err)
	}
	return queryForgotten(ctx, db, restored)
}

func queryForgotten(ctx context.Context, db *sql.DB, restored []string) ([]FreedFile, error) {
	rows, err := db.QueryContext(ctx, forgottenFreedFiles)
	if err != nil {
		return nil, fmt.Errorf("list offloaded files: %w", err)
	}
	defer rows.Close()
	var out []FreedFile
	for rows.Next() {
		var f FreedFile
		var nextStatus string
		if err := rows.Scan(&f.Volume, &f.VolumePath, &f.Path, &nextStatus); err != nil {
			return nil, fmt.Errorf("scan offloaded file: %w", err)
		}
		comesBack := nextStatus == StatusPresent && slices.Contains(restored, f.Volume)
		if nextStatus != StatusOffloaded && !comesBack {
			out = append(out, f)
		}
	}
	return out, rows.Err()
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
