package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/mbertschler/squirrel/pathselect"
)

// SetPeerMode records the mode which the peer answered for the volume.
func (s *Store) SetPeerMode(ctx context.Context, peer Peer, mode pathselect.Mode) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO peer_modes (peer_node_id, volume_id, archive, mutable_names) VALUES (?, ?, ?, ?)`,
		peer.NodeID, peer.VolumeID, mode.Name == pathselect.ModeArchive, strings.Join(mode.MutableNames, "\n"))
	if err != nil {
		return fmt.Errorf("record the mode of the volume on the peer: %w", err)
	}
	return nil
}

type peerMode struct {
	node string
	mode pathselect.Mode
}

// PeerModes returns the mode of the volume on each peer which has answered one, by
// the peer's node name.
func (s *Store) PeerModes(ctx context.Context, volumeID int64) (map[string]pathselect.Mode, error) {
	rows, err := queryRows(ctx, s.db, `
		SELECT n.name, m.archive, m.mutable_names FROM peer_modes m
		JOIN nodes n ON n.id = m.peer_node_id WHERE m.volume_id = ?`, scanPeerMode, volumeID)
	if err != nil {
		return nil, fmt.Errorf("list the modes of the volume on its peers: %w", err)
	}
	modes := make(map[string]pathselect.Mode, len(rows))
	for _, r := range rows {
		modes[r.node] = r.mode
	}
	return modes, nil
}

func scanPeerMode(row rowScanner) (peerMode, error) {
	var (
		out      peerMode
		archive  bool
		patterns string
	)
	err := row.Scan(&out.node, &archive, &patterns)
	out.mode.Name = pathselect.ModeMutable
	if archive {
		out.mode.Name = pathselect.ModeArchive
	}
	if patterns != "" {
		out.mode.MutableNames = strings.Split(patterns, "\n")
	}
	return out, err
}
