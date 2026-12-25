package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// gateOnKeyFile refuses a push that would copy the key file to its target.
// The refusal is recorded as a refused run; a dry run, and a volume that was
// never indexed, record none.
func gateOnKeyFile(ctx context.Context, s *store.Store, p Pair, opts Options) (Report, error) {
	rep := Report{Volume: p.Volume.Name, Destination: p.TargetName()}
	found, wayOut, err := keyInVolume(ctx, s, p.Volume)
	if err != nil || found == "" {
		return rep, err
	}
	refusal := fmt.Errorf("%s, and a push would copy it to %q: %s. If the volume was synced while the key lay in it, delete the copies at its destinations, make a new key with `squirrel key new` and start a new root, because the old key still opens what is there: %w",
		found, p.TargetName(), wayOut, ErrRefused)
	vol, err := s.GetVolumeByName(ctx, p.Volume.Name)
	if err != nil || opts.DryRun {
		return rep, refusal
	}
	spec, err := refusedRunSpec(ctx, s, vol.ID, p)
	if err != nil {
		return rep, fmt.Errorf("%w (also failed to record the refusal as a run: %w)", refusal, err)
	}
	return recordSyncRefusal(ctx, s, spec, &rep, refusal)
}

// refusedRunSpec names the target of a refused push, with the peer's row for a
// push to a machine.
func refusedRunSpec(ctx context.Context, s *store.Store, volID int64, p Pair) (store.SyncRunSpec, error) {
	spec := store.SyncRunSpec{VolumeID: volID, Destination: p.TargetName()}
	if p.Node == nil {
		return spec, nil
	}
	peer, err := s.GetOrCreatePeerNode(ctx, p.Node.Name, p.Node.Endpoint.String(), false)
	if err != nil {
		return spec, fmt.Errorf("record peer node: %w", err)
	}
	spec.PeerNodeID = sql.NullInt64{Int64: peer.ID, Valid: true}
	return spec, nil
}

// keyInVolume says where a push of v would find the key, and the way out:
// the key file lies in v, or the index holds an exact copy of it there. found
// is empty when neither is so.
func keyInVolume(ctx context.Context, s *store.Store, v *config.Volume) (found, wayOut string, err error) {
	if v.HoldsKeyFile() {
		return fmt.Sprintf("the key file %s lies in volume %q", v.KeyFile, v.Name),
			"move the config and the key file out of every volume and name the config with --config or SQUIRREL_CONFIG, and if the key file is a link, move the file it points to", nil
	}
	content := v.KeyFileContent()
	if content == nil {
		return "", "", nil
	}
	vol, err := s.GetVolumeByName(ctx, v.Name)
	if store.IsNotFound(err) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("look for a copy of the key file in volume %q: %w", v.Name, err)
	}
	sum := blake3.Sum256(content)
	file, err := s.GetPresentByBlake3InVolume(ctx, vol.ID, sum[:])
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", "", nil
	case err != nil:
		return "", "", fmt.Errorf("look for a copy of the key file in volume %q: %w", v.Name, err)
	}
	return fmt.Sprintf("%s in volume %q is a copy of the key file %s", filepath.Join(v.Path, filepath.FromSlash(file.Path)), v.Name, v.KeyFile),
		fmt.Sprintf("delete that copy, or move it out of every volume, and run `squirrel index %s`", v.Name), nil
}
