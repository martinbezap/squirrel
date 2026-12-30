package sync

import (
	"fmt"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/syncproto"
)

// takeMode takes the mode of the volume from the machine's answer, and records it
// for the commands which run without a connection.
func (d *nodeSyncDriver) takeMode(resp syncproto.FilesResponse) error {
	d.mode = pathselect.Mode{Name: resp.Mode, MutableNames: resp.MutableNames}
	if d.mode.Name != pathselect.ModeArchive && d.mode.Name != pathselect.ModeMutable {
		return fmt.Errorf("%s answered without a mode for %s", d.node.Name, d.vol.Name)
	}
	if d.opts.DryRun {
		return nil
	}
	return d.store.SetPeerMode(d.ctx, d.peer(), d.mode)
}
