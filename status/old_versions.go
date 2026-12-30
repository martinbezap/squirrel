package status

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// OldVersions counts the files that wait in the folder's .squirrel-history, on a
// machine that no other syncs to, until a sync removes them.
type OldVersions struct {
	Files int
	Bytes int64
	// Overdue counts those listed longer ago than KeptFor, which is
	// keep_replaced_for as a config writes it. It is zero where that is "0s".
	Overdue int
	KeptFor string
}

func oldVersions(ctx context.Context, s *store.Store, vol *config.Volume, volID int64) (OldVersions, error) {
	var old OldVersions
	receives, err := s.ReceivesSyncs(ctx, volID)
	if err != nil || receives {
		return old, err
	}
	rows, err := s.ListHistoryListedBy(ctx, volID, math.MaxInt64)
	if err != nil {
		return old, err
	}
	old.Files, old.KeptFor = len(rows), vol.KeepReplacedText()
	for _, row := range rows {
		old.Bytes += row.SizeBytes
	}
	if vol.KeepReplacedFor > 0 {
		overdue, err := s.ListHistoryListedBy(ctx, volID, time.Now().Add(-vol.KeepReplacedFor).UnixNano())
		if err != nil {
			return old, err
		}
		old.Overdue = len(overdue)
	}
	return old, nil
}

// OldVersionsLabel says how many old versions wait in the volume's history, and is
// empty where there is none.
func OldVersionsLabel(v VolumeStatus) string {
	old := v.OldVersions
	if old.Files == 0 {
		return ""
	}
	line := fmt.Sprintf("%d old file(s) wait in .squirrel-history (%s)", old.Files, HumanBytes(old.Bytes))
	if old.Overdue > 0 {
		line += fmt.Sprintf(", %d of them longer than %s", old.Overdue, old.KeptFor)
	}
	return line
}
