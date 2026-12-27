package sync

import (
	"context"
	"fmt"

	"github.com/mbertschler/squirrel/store"
)

// lostAlarmDetail is the alarm's detail for a mirror copy found lost.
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
		return msg + ", and no file here holds its content; " + nowInAlarm(h.dest.Name), nil
	default:
		return msg + ", and no file here holds its content", nil
	}
}

// alarmForUnacknowledgedLosses latches the alarm for a lost copy of the
// volume that no push can write again and no acknowledgement covers. A push
// that found it lost while the file was still here, and failed before writing
// it again, raised none.
func (h *mirrorHandler) alarmForUnacknowledgedLosses(ctx context.Context, rep *Report, volumeID, runID int64) error {
	lost, err := h.store.ListUnacknowledgedLosses(ctx, h.dest.Name, volumeID)
	if err != nil {
		return fmt.Errorf("list lost mirror paths on %q: %w", h.dest.Name, err)
	}
	if len(lost) == 0 {
		return nil
	}
	raised, err := h.store.RaiseDestinationAlarm(ctx, h.dest.Name, store.AlarmKindVerifyMismatch, lostAlarmDetail, runID)
	if raised {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("destination %q lost %s, and no file here holds its content any more; %s",
			h.dest.Name, storedCopyName(lost[0]), nowInAlarm(h.dest.Name)))
	}
	return err
}

// nowInAlarm tells that this push put the destination into alarm, and the
// way out.
func nowInAlarm(destination string) string {
	return fmt.Sprintf("the destination is now in alarm: run `squirrel verify %s` for what it lacks, and `squirrel verify clear-alarm %s` once you have dealt with it", destination, destination)
}
