package sync

import (
	"context"
	"fmt"
	"slices"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// deletedFilesOf checks the deleted files that the machine named peer listed.
func deletedFilesOf(peer string, entries []syncproto.DeletedFile) ([]peerFile, error) {
	files := make([]peerFile, len(entries))
	for i, e := range entries {
		file, err := peerFileOf(peer, syncproto.FileEntry{Path: e.Path, Blake3Hex: e.Blake3Hex, SizeBytes: e.SizeBytes, MtimeNs: e.MtimeNs})
		if err != nil {
			return nil, err
		}
		files[i] = file
	}
	return files, nil
}

// addDeleted adds to wanted the deleted files below each named path at and below
// which the machine lists no file: a deleted file, or a folder that is gone as a
// whole. A warning counts the other deleted files that the paths cover.
func (pr *peerRestore) addDeleted(rep *Report, wanted []peerFile, listed []listedFile) []peerFile {
	named := pr.run.named
	if !named.Narrowed() {
		return wanted
	}
	gone := slices.DeleteFunc(slices.Clone(named.Selectors()), func(sel string) bool {
		return slices.ContainsFunc(listed, func(f listedFile) bool {
			_, below := pathselect.Selectors{sel}.Match(f.rel)
			return below && !pr.vol.Ignored.Has(f.rel)
		})
	})
	taken := make(map[string]bool, len(wanted))
	for _, f := range wanted {
		taken[f.rel] = true
	}
	var stay []string
	for _, f := range pr.deleted {
		if _, ok := gone.Match(f.rel); ok {
			named.Takes(f.rel)
			pr.putBack = append(pr.putBack, f)
			if !taken[f.rel] {
				wanted = append(wanted, f)
			}
		} else if named.Covers(f.rel) && !slices.Contains(pr.left, f.rel) {
			stay = append(stay, f.rel)
		}
	}
	if len(stay) > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s has %d deleted file(s) below what you named, such as %s: they stay deleted, "+
			"as other files are still there. To bring one back, name it, or a folder of which nothing is left, "+
			"as in `squirrel restore %s %q --from %[1]s`", rep.Destination, len(stay), firstNames(stay), pr.vol.Name, stay[0]))
	}
	return wanted
}

// recordPutBack records, for the asked machine and for each the folder syncs to,
// that the deleted files this restore places are back on purpose: the next sync
// then sends them, also from a machine which never had them. A restore into
// another directory and a dry run record nothing.
func (pr *peerRestore) recordPutBack(ctx context.Context) error {
	if len(pr.putBack) == 0 || pr.placer.target != pr.vol.Path {
		return nil
	}
	peers, err := peerRows(ctx, pr.store, pr.run.volID, pr.syncsTo)
	if err != nil {
		return err
	}
	if err := pr.refuseOlderIndex(ctx, peers[0]); err != nil || pr.dryRun {
		return err
	}
	files := make([]store.AgreedFile, len(pr.putBack))
	for i, f := range pr.putBack {
		files[i] = store.AgreedFile{Path: f.rel, Blake3: f.digest}
	}
	for _, peer := range peers {
		if err := pr.store.AgreeDeleted(ctx, peer, files); err != nil {
			return err
		}
	}
	return nil
}

func peerRows(ctx context.Context, s *store.Store, volumeID int64, nodes []*config.Node) ([]store.Peer, error) {
	peers := make([]store.Peer, len(nodes))
	for i, node := range nodes {
		row, err := s.GetOrCreatePeerNode(ctx, node.Name, node.Endpoint.String(), true)
		if err != nil {
			return nil, fmt.Errorf("record peer node: %w", err)
		}
		peers[i] = store.Peer{NodeID: row.ID, VolumeID: volumeID}
	}
	return peers, nil
}

// refuseOlderIndex fails where the next sync would find an index that went back
// in time, and forget that these files are back.
func (pr *peerRestore) refuseOlderIndex(ctx context.Context, peer store.Peer) error {
	own, peers, err := olderThanLastSync(ctx, pr.store, peer, pr.lastSent, pr.lastReceived)
	if err != nil || !own && !peers {
		return err
	}
	name := pr.client.node.Name
	return fmt.Errorf("nothing was written: the index of this machine or of %s is older than their last sync, so the next sync would delete these files again. "+
		"Run `squirrel sync %s` first, then restore them", name, pr.vol.Name)
}
