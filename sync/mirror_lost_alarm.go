package sync

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// lostAlarmDetail is the alarm's detail for a mirror copy a push found lost.
const lostAlarmDetail = "mirror copies changed or missing"

// markLost records that the recorded version a push looked at is gone or
// changed, and returns the warning that says so. The destination goes into
// alarm when the volume holds the version's content nowhere, since no push
// can write it again.
func (h *mirrorHandler) markLost(ctx context.Context, volumeID, runID int64, row store.RemotePath, why string) (string, error) {
	gone, raised, err := h.store.LosePushedRemotePath(ctx, volumeID, row, store.DestinationAlarm{
		Destination: h.dest.Name, Kind: store.AlarmKindVerifyMismatch,
		Detail: lostAlarmDetail, RaisedRunID: runID,
	})
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("destination %q: %s %s — it was changed behind squirrel's back, so its record no longer counts as a copy", h.dest.Name, row.Path, why)
	switch {
	case !gone:
		return msg + ", and a push writes it again while the index holds it", nil
	case raised:
		return msg + ", and no file here holds its content; " + h.nowInAlarm(), nil
	default:
		return msg + ", and no file here holds its content", nil
	}
}

// alarmForDropped latches the alarm for a lost copy the destination has not
// got back, whose content the volume stopped holding since the last
// successful sync. A push that found it lost while the file was still here,
// and failed before writing it again, raised none.
func (h *mirrorHandler) alarmForDropped(ctx context.Context, rep *Report, runID int64, ops *mirrorOps) error {
	if len(ops.dropped) == 0 {
		return nil
	}
	lost, err := h.store.ListUnheldLostPaths(ctx, h.dest.Name)
	if err != nil {
		return fmt.Errorf("list lost mirror paths on %q: %w", h.dest.Name, err)
	}
	for _, r := range lost {
		if !ops.dropped[r.ContentID] {
			continue
		}
		held, err := h.store.VolumeHoldsContent(ctx, ops.volumeID, r.ContentID)
		if err != nil {
			return err
		}
		if held {
			continue
		}
		raised, err := h.store.RaiseDestinationAlarm(ctx, h.dest.Name, store.AlarmKindVerifyMismatch, lostAlarmDetail, runID)
		if raised {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("destination %q lost %s, and no file here holds its content any more; %s",
				h.dest.Name, storedCopyName(r), h.nowInAlarm()))
		}
		return err
	}
	return nil
}

// nowInAlarm tells that this push put the destination into alarm, and the
// way out.
func (h *mirrorHandler) nowInAlarm() string {
	return fmt.Sprintf("the destination is now in alarm: run `squirrel verify %s` for what it lacks, and `squirrel verify ack %s` once you have dealt with it", h.dest.Name, h.dest.Name)
}
