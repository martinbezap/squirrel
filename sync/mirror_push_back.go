package sync

import (
	"context"
	"encoding/hex"
	"slices"

	"github.com/mbertschler/squirrel/store"
)

// takeBackLost puts the lost version of rel whose bytes are there again back
// on record, so that displace moves it as that version. A read of the bytes is
// what identifies it; a copy that can't be read moves as unrecorded bytes.
func (w *mirrorWriter) takeBackLost(ctx context.Context, rel string, e entry) error {
	if _, ok := w.liveAt(rel); ok || e.kind != kindFile {
		return nil
	}
	lost, err := w.h.store.ListLostRemotePathsAt(ctx, w.h.dest.Name, w.volumeID, rel)
	if err != nil {
		return err
	}
	lost = slices.DeleteFunc(lost, func(r store.StoredRemotePath) bool { return !matchesRecord(e, r.RemotePath) })
	if len(lost) == 0 {
		return nil
	}
	sum, err := readBack(ctx, w.tr, w.h.liveName(rel))
	if err != nil {
		return ctx.Err()
	}
	got := hex.EncodeToString(sum)
	i := slices.IndexFunc(lost, func(r store.StoredRemotePath) bool { return recordedSum(mirrorCopy{StoredRemotePath: r}) == got })
	if i < 0 {
		return nil
	}
	taken, err := w.h.store.TakeBackRemotePath(ctx, lost[i].ID, got, w.runID)
	if !taken {
		return err
	}
	back := lost[i].RemotePath
	back.State = store.RemotePathLive
	w.mu.Lock()
	defer w.mu.Unlock()
	w.live.set(back)
	return nil
}
