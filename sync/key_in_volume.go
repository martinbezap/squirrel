package sync

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// refuseKeyInVolume refuses the push of a volume that holds the key file,
// which the push would copy to the target. A dry run, and a volume that was
// never indexed, record no run.
func refuseKeyInVolume(ctx context.Context, s *store.Store, p Pair, opts Options) (Report, error) {
	rep := Report{Volume: p.Volume.Name, Destination: p.TargetName()}
	refusal := fmt.Errorf("the key file %s lies in volume %q, which would copy it to %q: move the config and the key file out of every volume and name the config with --config or SQUIRREL_CONFIG, and if the key file is a link, move the file it points to. If the volume was synced while the key file lay in it, delete the copies at its destinations, make a new key with `squirrel key new` and start a new root, because the old key still opens what is there: %w",
		p.Volume.KeyFile, p.Volume.Name, p.TargetName(), ErrRefused)
	vol, err := s.GetVolumeByName(ctx, p.Volume.Name)
	switch {
	case opts.DryRun || store.IsNotFound(err):
		return rep, refusal
	case err != nil:
		return rep, fmt.Errorf("%w (also failed to record the refusal as a run: %w)", refusal, err)
	}
	return recordSyncRefusal(ctx, s, vol.ID, p.TargetName(), &rep, refusal)
}
