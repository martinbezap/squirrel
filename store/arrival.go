package store

import (
	"context"
	"fmt"
)

// RecordArrival lists a file which the run r.LastSeenRunID has found in its
// place, as Upsert does. The digests which count it stay unknown until
// FillUnknownFolderHashes, so that listing the files of a folder one by one
// costs no more than listing them at once. It refuses a run that has ended with
// ErrAlreadyFinished.
func (s *Store) RecordArrival(ctx context.Context, r FileRow, prov *Provenance) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin arrival of %q: %w", r.Path, err)
	}
	defer tx.Rollback()

	if err := requireRunNotEndedTx(ctx, tx, r.LastSeenRunID); err != nil {
		return err
	}
	folderID, err := upsertRowInTx(ctx, tx, r, prov)
	if err != nil {
		return err
	}
	if err := forgetFolderHashesTx(ctx, tx, folderID); err != nil {
		return err
	}
	return tx.Commit()
}
