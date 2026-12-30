package sync

import (
	"fmt"

	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/syncproto"
)

// takeMode takes the mode of the volume from the machine's answer, records it for
// the commands which run without a connection, and refuses where this machine's
// config or another machine says otherwise about the folder.
func (d *nodeSyncDriver) takeMode(resp syncproto.FilesResponse) error {
	d.mode = pathselect.Mode{Name: resp.Mode, MutableNames: resp.MutableNames}
	if d.mode.Name != pathselect.ModeArchive && d.mode.Name != pathselect.ModeMutable {
		return fmt.Errorf("%s answered without a mode for %s", d.node.Name, d.vol.Name)
	}
	if !d.opts.DryRun {
		if err := d.store.SetPeerMode(d.ctx, d.peer(), d.mode); err != nil {
			return err
		}
	}
	return d.refuseOtherMode()
}

// refuseOtherMode fails where a sync to this machine would follow one mode, and
// this machine's config or a sync of the folder to another machine follows another.
func (d *nodeSyncDriver) refuseOtherMode() error {
	if own := d.vol.Mode; own.Name != "" && !own.Equal(d.mode) {
		self, err := d.selfName()
		if err != nil {
			return err
		}
		return fmt.Errorf("%s is %s on %s and %s on %s. No sync of it to %[3]s until both say the same",
			d.vol.Name, d.mode, d.node.Name, own, self)
	}
	peers, err := d.store.PeerModes(d.ctx, d.volID)
	if err != nil {
		return err
	}
	for _, name := range d.vol.SyncTo {
		if other, ok := peers[name]; ok && name != d.node.Name && !other.Equal(d.mode) {
			return fmt.Errorf("%s is %s on %s and %s on %s. No sync of it to either until both say the same",
				d.vol.Name, d.mode, d.node.Name, other, name)
		}
	}
	return nil
}
