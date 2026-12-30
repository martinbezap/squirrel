package sync

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/deletions"
	"github.com/mbertschler/squirrel/pathselect"
	"github.com/mbertschler/squirrel/sqlitefiles"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// Replacement is an edited version of a file which is to take the file's name.
type Replacement struct {
	Original, Edited string
}

// PairToReplace pairs each edited version which the paths name, itself, by its
// original or by a folder, with the file it is named after. It goes by the names
// in the index alone, and leaves an original with several versions and a path
// without any.
func PairToReplace(ctx context.Context, s *store.Store, vol *config.Volume, paths []string) (pairs []Replacement, left []syncproto.LeftFile, err error) {
	volume, selectors, err := commandFolder(ctx, s, vol, "replace in", paths)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.LoadVolumeIndex(ctx, volume.ID)
	if err != nil {
		return nil, nil, err
	}
	selection := pathselect.Select(selectors)
	versions := map[string][]string{}
	for _, p := range slices.Sorted(maps.Keys(rows)) {
		original := path.Join(path.Dir(p), syncproto.Unlabelled(path.Base(p)))
		if original == p || rows[p].Status == store.StatusMissing || isReservedFolderPath(p) || vol.Ignored.Has(p) {
			continue
		}
		if _, listed := rows[original]; !listed && !selection.Names(p) {
			continue
		}
		if itself, byOriginal := selection.Takes(p), selection.Takes(original); itself || byOriginal {
			versions[original] = append(versions[original], p)
		}
	}
	for _, original := range slices.Sorted(maps.Keys(versions)) {
		edited := versions[original]
		if named := slices.DeleteFunc(slices.Clone(edited), func(p string) bool { return !selection.Names(p) }); len(named) > 0 {
			edited = named
		}
		if len(edited) > 1 {
			why := fmt.Sprintf("%d edited versions lie beside it, name the version you want: %s", len(edited), strings.Join(edited, ", "))
			left = append(left, syncproto.LeftFile{Path: original, Why: why})
			continue
		}
		pairs = append(pairs, Replacement{Original: original, Edited: edited[0]})
	}
	for _, missed := range selection.Missed() {
		left = append(left, syncproto.LeftFile{Path: missed, Why: "no edited version to put there"})
	}
	return pairs, left, nil
}

// Replace works on this machine alone. For each pair it checks both files, moves
// the original to the folder's history, gives the edited version its name and
// records the original as deleted with every hub. An index run and a sync carry
// that on. It returns the pairs which have the name now, and why the others stay.
func Replace(ctx context.Context, s *store.Store, vol *config.Volume, hubs []*config.Node, pairs []Replacement, operator string) (done []Replacement, left []syncproto.LeftFile, err error) {
	volume, err := s.GetVolumeByName(ctx, vol.Name)
	if err != nil {
		return nil, nil, err
	}
	folder, err := s.LockVolume(volume.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("replace in %s refused, %w: run the command again in a moment", vol.Name, err)
	}
	defer func() { _ = folder.Close() }()
	peers, err := peerRows(ctx, s, volume.ID, hubs)
	if err != nil {
		return nil, nil, err
	}
	runID, err := deletions.BeginRun(ctx, s, volume, "replace in")
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = errors.Join(err, finishReplacement(ctx, s, runID, len(done), len(left), err)) }()
	audit := store.RunAuditEntry{RunID: runID, Transition: store.TransitionDelete, Operator: operator, Note: fmt.Sprintf("volume=%s replace=%q", vol.Name, pairs)}
	if err := s.AppendRunAudit(ctx, audit); err != nil {
		return nil, nil, err
	}
	for _, pair := range pairs {
		why, err := swapIn(ctx, s, vol, hubs, peers, runID, pair)
		if err != nil {
			return done, left, err
		}
		if why != "" {
			left = append(left, syncproto.LeftFile{Path: pair.Edited, Why: why})
			continue
		}
		done = append(done, pair)
	}
	return done, left, nil
}

func finishReplacement(ctx context.Context, s *store.Store, runID int64, done, left int, failed error) error {
	status, message := store.RunStatusSuccess, ""
	switch {
	case failed != nil:
		status, message = store.RunStatusFailed, failed.Error()
	case left > 0:
		status = store.RunStatusPartial
	}
	return finishRunRow(context.WithoutCancel(ctx), s, runID, status, message, int64(done), knownChanged(int64(done)))
}

// swapIn checks one pair and carries it out, or says why it stays as it is. The
// peers are the index's rows of the hubs.
func swapIn(ctx context.Context, s *store.Store, vol *config.Volume, hubs []*config.Node, peers []store.Peer, runID int64, pair Replacement) (why string, err error) {
	edited, err := s.GetByPath(ctx, peers[0].VolumeID, pair.Edited)
	if err != nil {
		return "", err
	}
	original, err := s.GetByPath(ctx, peers[0].VolumeID, pair.Original)
	if store.IsNotFound(err) {
		return "there is no " + pair.Original + " to replace", nil
	}
	if err != nil {
		return "", err
	}
	if why := whyNotReplaced(vol, pair, original, edited); why != "" {
		return why, nil
	}
	for i, peer := range peers {
		agreed, err := s.GetAgreed(ctx, peer, pair.Original)
		if err != nil || !bytes.Equal(agreed.Blake3, original.Blake3) {
			return fmt.Sprintf("%s has not reached %s as it is here: run `squirrel sync %s` first", pair.Original, hubs[i].Name, vol.Name), err
		}
	}
	driver := &nodeSyncDriver{vol: vol, report: &Report{RunID: runID}}
	aside, err := driver.setAside(pair.Original)
	if err != nil {
		return err.Error(), nil
	}
	if err := driver.moveUnused(pair.Edited, pair.Original); err != nil {
		return errors.Join(err, driver.putBack(aside, pair.Original)).Error(), nil
	}
	return "", agreeReplaced(context.WithoutCancel(ctx), s, peers, store.AgreedFile{Path: pair.Original, Blake3: original.Blake3})
}

// agreeReplaced records the replaced original as deleted with every hub.
func agreeReplaced(ctx context.Context, s *store.Store, peers []store.Peer, original store.AgreedFile) error {
	for _, peer := range peers {
		if err := s.AgreeDeleted(ctx, peer, []store.AgreedFile{original}); err != nil {
			return err
		}
	}
	return nil
}

func whyNotReplaced(vol *config.Volume, pair Replacement, original, edited store.FileRow) string {
	switch {
	case edited.Status == store.StatusOffloaded:
		return "it is offloaded here"
	case edited.Status != store.StatusPresent || whyNotAsked(vol, edited) != "":
		return "it has changed or gone since the last index run: run `squirrel index " + vol.Name + "` first"
	case original.Status != store.StatusPresent:
		return pair.Original + " is " + original.Status + " here"
	case whyNotAsked(vol, original) != "":
		return pair.Original + ": " + whyNotAsked(vol, original)
	case original.DamagedInto(edited.Blake3, edited.SizeBytes, edited.MtimeNs):
		return "it has the size and modification time of " + pair.Original + ", which a sync takes for damage and not for an edit: " +
			"change its time with `touch`, run `squirrel index " + vol.Name + "` and replace again"
	}
	a, b := filepath.Join(vol.Path, filepath.FromSlash(pair.Edited)), filepath.Join(vol.Path, filepath.FromSlash(pair.Original))
	if err := cmp.Or(sqlitefiles.InUse(a, a), sqlitefiles.InUse(b, b)); err != nil {
		return err.Error()
	}
	return ""
}
