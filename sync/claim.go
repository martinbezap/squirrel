package sync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/volmark"
)

// ClaimRestoreFolders prepares the volume folders of a machine being
// restored: it creates each missing one and writes the volume marker into
// each empty one. A folder that already carries its volume's marker passes.
// One that holds files without a marker, or carries another volume's, is
// refused, and every folder is checked before the first is created or marked.
// Each marker records that its folder waits for the restore from from. See
// claimFolder for what a claim forgets.
func ClaimRestoreFolders(ctx context.Context, s *store.Store, vols []*config.Volume, from string) error {
	var unclaimed []*config.Volume
	for _, vol := range vols {
		claim, err := needsClaim(vol)
		if err != nil {
			return err
		}
		if claim {
			unclaimed = append(unclaimed, vol)
		}
	}
	for _, vol := range vols {
		if err := noteRestore(ctx, s, vol, slices.Contains(unclaimed, vol), from); err != nil {
			return fmt.Errorf("volume %q: %w", vol.Name, err)
		}
	}
	return nil
}

// noteRestore writes the folder's marker under its offload lock.
func noteRestore(ctx context.Context, s *store.Store, vol *config.Volume, claim bool, from string) error {
	v, err := s.GetVolumeByName(ctx, vol.Name)
	if store.IsNotFound(err) {
		v, err = s.CreateVolume(ctx, vol.Name, vol.Path)
	}
	if err != nil {
		return err
	}
	lock, err := s.LockOffload(v.ID)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if claim {
		return claimFolder(ctx, s, v.ID, vol, from)
	}
	return volmark.SetUnfinishedRestore(vol.Path, from)
}

func needsClaim(vol *config.Volume) (bool, error) {
	err := volmark.Validate(vol.Path, vol.Name)
	if err == nil {
		return false, nil
	}
	if _, ok := errors.AsType[*volmark.ErrMismatch](err); ok {
		return false, fmt.Errorf("volume %q: %w (refusing to restore over a different volume's tree)", vol.Name, err)
	}
	if !errors.Is(err, volmark.ErrMissing) {
		return false, fmt.Errorf("volume %q marker check: %w", vol.Name, err)
	}
	entry, err := firstLocalVolumeEntry(vol.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("volume %q: %w", vol.Name, err)
	}
	if entry != "" {
		return false, fmt.Errorf("volume %q at %s holds %s and has no %s marker — refusing to claim it (move the files elsewhere first, or restore with `--to <scratch>`)", vol.Name, vol.Path, entry, volmark.MarkerName)
	}
	return true, nil
}

// claimFolder writes a new marker into an empty folder. The new one names no
// offload, so an index which went back would count as current: the files which it
// records as missing lose their agreements first.
func claimFolder(ctx context.Context, s *store.Store, volumeID int64, vol *config.Volume, unfinished string) error {
	if err := os.MkdirAll(vol.Path, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("a link leads nowhere, so mount the disk or create the folder it leads to (%w)", err)
		}
		return fmt.Errorf("create folder: %w", err)
	}
	m, err := selfMarker(ctx, s, vol.Name)
	if err != nil {
		return err
	}
	if err := s.ForgetAgreedOnMissing(ctx, volumeID); err != nil {
		return err
	}
	m.UnfinishedRestore = unfinished
	return volmark.Write(vol.Path, m)
}
