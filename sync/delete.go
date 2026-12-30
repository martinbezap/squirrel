package sync

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
	"github.com/mbertschler/squirrel/volmark"
)

// Selected are the files of this machine which the paths given to `squirrel
// delete` name.
type Selected struct {
	Files []syncproto.DeletedFile
	// Bytes is their size, which a machine reads before it deletes them.
	Bytes int64
	// Left are the named files which no machine is asked to delete, and why.
	Left []syncproto.LeftFile
	// Missed are the paths which name no file of the index.
	Missed []string
}

// SelectToDelete picks from the index of this machine the files which the paths
// name, those gone from the disk included.
func SelectToDelete(ctx context.Context, s *store.Store, vol *config.Volume, paths []string) (Selected, error) {
	var out Selected
	volume, selectors, err := commandFolder(ctx, s, vol, "delete from", paths)
	if err != nil {
		return out, err
	}
	rows, missed, err := deletions.Named(ctx, s, volume.ID, selectors, func(path string) bool {
		return isReservedFolderPath(path) || vol.Ignored.Has(path)
	})
	out.Missed = missed
	for _, row := range rows {
		if why := whyNotAsked(vol, row); why != "" {
			out.Left = append(out.Left, syncproto.LeftFile{Path: row.Path, Why: why})
			continue
		}
		out.Files = append(out.Files, syncproto.DeletedFile{Path: row.Path, Blake3Hex: hex.EncodeToString(row.Blake3)})
		out.Bytes += row.SizeBytes
	}
	return out, err
}

// commandFolder is the index's row of vol, whose folder a command is about to
// work in, and the paths given to it.
func commandFolder(ctx context.Context, s *store.Store, vol *config.Volume, verb string, paths []string) (store.Volume, pathselect.Selectors, error) {
	selectors, err := pathselect.Clean(paths)
	if err != nil {
		return store.Volume{}, nil, err
	}
	volume, err := s.GetVolumeByName(ctx, vol.Name)
	if err != nil {
		return volume, nil, err
	}
	if volume.Path != vol.Path {
		return volume, nil, volmark.MovedError(vol.Name, volume.Path, vol.Path)
	}
	if err := volmark.Validate(vol.Path, vol.Name); err != nil {
		return volume, nil, fmt.Errorf("%s %s refused: %w at %s", verb, vol.Name, err, vol.Path)
	}
	return volume, selectors, nil
}

// whyNotAsked is empty where the disk holds what the index says about the file:
// its content, or nothing for a missing one.
func whyNotAsked(vol *config.Volume, row store.FileRow) string {
	abs := filepath.Join(vol.Path, filepath.FromSlash(row.Path))
	_, err := os.Lstat(abs)
	switch {
	case row.Status == store.StatusOffloaded:
		return "it is offloaded here: run `squirrel delete` on the hub"
	case row.Status == store.StatusPresent && HoldsContent(abs, row.SizeBytes, row.Blake3):
		return ""
	case row.Status == store.StatusMissing && os.IsNotExist(err):
		return ""
	}
	return "it has changed here since the last index run: run `squirrel index " + vol.Name + "` first"
}

// AskDelete asks the machine to delete files, of the given size together.
func AskDelete(ctx context.Context, node *config.Node, req syncproto.DeleteRequest, bytes int64) (syncproto.DeleteResponse, error) {
	client := newNodeClient(node)
	ctx, cancel := context.WithTimeout(ctx, client.workAllowance(bytes))
	defer cancel()
	req.ProtocolVersion = syncproto.ProtocolVersion
	var resp syncproto.DeleteResponse
	return resp, client.do(ctx, "/v1/sync/delete", req, &resp)
}
