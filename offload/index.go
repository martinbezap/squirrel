package offload

import (
	"context"

	"github.com/mbertschler/squirrel/store"
)

// Index is a volume's file rows, read once for everything that counts them.
type Index struct {
	// Rows is each path's live row, as LoadVolumeIndex returns them.
	Rows map[string]store.FileRow
	// Superseded is the history behind them.
	Superseded []store.FileRow
	self       int64
	// introduced is the run each content was introduced in, over all its rows.
	introduced map[int64]int64
}

// LoadIndex reads the volume's rows.
func LoadIndex(ctx context.Context, s *store.Store, volumeID int64) (*Index, error) {
	self, err := s.GetSelfNode(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.LoadVolumeIndex(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	superseded, err := s.ListSupersededFiles(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	x := &Index{Rows: rows, Superseded: superseded, self: self.ID, introduced: make(map[int64]int64, len(rows))}
	for _, row := range rows {
		x.introduce(row)
	}
	for _, row := range superseded {
		x.introduce(row)
	}
	return x, nil
}

func (x *Index) introduce(row store.FileRow) {
	if run, seen := x.introduced[row.ContentID]; !seen || row.FirstSeenRunID < run {
		x.introduced[row.ContentID] = row.FirstSeenRunID
	}
}

// Origin is the node and run the row's content counts under: the recorded
// origin, or this node and the run that introduced the content.
func (x *Index) Origin(row store.FileRow) (node, run int64) {
	if row.OriginNodeID.Valid && row.OriginRunID.Valid {
		return row.OriginNodeID.Int64, row.OriginRunID.Int64
	}
	return x.self, x.introduced[row.ContentID]
}
