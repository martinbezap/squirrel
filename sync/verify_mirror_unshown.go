package sync

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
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
		p.lostIn[r.VolumeID] = true
	}
	names, earlier := NameLostCopies(lost)
	p.rep.PathsMissing = append(p.rep.PathsMissing, names...)
	p.rep.PathsEarlier = earlier
	return nil
}

// NameLostCopies names each lost copy, and counts by name those that are earlier
// versions of what was written at their path since.
func NameLostCopies(lost []store.StoredRemotePath) (names []string, earlier map[string]int) {
	earlier = map[string]int{}
	for _, r := range lost {
		name := storedCopyName(r)
		names = append(names, name)
		if r.Superseded {
			earlier[name]++
		}
	}
	return names, earlier
}
