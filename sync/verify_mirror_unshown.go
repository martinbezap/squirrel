package sync

import (
	"context"
	"fmt"
)

// reportUnshownLosses names, as missing, each copy the mirror lost and has not
// got back that no finished verify pass reported, and puts this pass's run on
// it: a sync found it, or a pass that did not end.
func (p *mirrorPass) reportUnshownLosses(ctx context.Context) error {
	lost, err := p.s.ListUnshownLostPaths(ctx, p.dest.Name, p.rep.RunID)
	if err != nil {
		return fmt.Errorf("list unreported lost copies on %q: %w", p.dest.Name, err)
	}
	for _, r := range lost {
		if err := p.s.SetRemotePathLostRun(ctx, r.ID, p.rep.RunID); err != nil {
			return err
		}
		p.rep.PathsMissing = append(p.rep.PathsMissing, storedCopyName(r))
		p.lostIn[r.VolumeID] = true
	}
	return nil
}
