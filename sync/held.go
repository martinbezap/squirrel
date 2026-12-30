package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/syncproto"
)

// machineBatchFiles is how many freed files one question to a machine names.
const machineBatchFiles = 200

// HeldAsker returns a function that asks node which of a volume's files it
// still has on its disk, with one answer per file in request order. A request
// with Read waits as long as reading ReadBytes may take.
func HeldAsker(node *config.Node) func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
	return heldAsker(newNodeClient(node))
}

func heldAsker(client *nodeClient) func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
	return func(ctx context.Context, req syncproto.HeldRequest) ([]syncproto.HeldAnswer, error) {
		if !req.Read {
			return client.held(ctx, req)
		}
		reading, cancel := context.WithTimeout(ctx, client.workAllowance(req.ReadBytes))
		defer cancel()
		answers, err := client.held(reading, req)
		if err != nil && ctx.Err() == nil && reading.Err() != nil {
			err = fmt.Errorf("%w: %w", syncproto.ErrReadNotFinished, err)
		}
		return answers, err
	}
}

// MachineCheck is what a verify pass over a machine found of the files freed on
// its word.
type MachineCheck struct {
	// Machine is set on a pass over a machine.
	Machine bool
	// Freed counts the files the pass had to ask about.
	Freed int
	// Lost are the freed files the machine no longer holds.
	Lost []LostFreedFile
	// LostAcknowledged names the ones whose loss an operator acknowledged.
	LostAcknowledged []string
}

// LostFreedFile is a freed file the machine no longer holds: its volume and path,
// and the reason the machine gave, both printable.
type LostFreedFile struct{ Name, Why string }

// Printable blanks whatever a terminal would act on in a file name or a text
// from another machine.
func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s)
}

func freedFileName(volume, rel string) string { return Printable(path.Join(volume, rel)) }

func freedLossDetail(volume, rel string, more int) string {
	return lostSentence(freedFileName(volume, rel), more)
}

func lostSentence(name string, more int) string {
	if more > 0 {
		return fmt.Sprintf("the offloaded file %s is lost, and %d more", name, more)
	}
	return fmt.Sprintf("the offloaded file %s is lost", name)
}

// VerifyMachine asks node about every file this machine freed on its word and
// records what node no longer holds as lost, which latches the alarm of node.
// It contacts node and records a run only while there are such files, or records
// one without contact to end what still stands against node. It shares the lock,
// the run, the audit note and the alarm of VerifyRemote.
func VerifyMachine(ctx context.Context, s *store.Store, node *config.Node) (RemoteVerifyReport, error) {
	rep := RemoteVerifyReport{Destination: node.Name, MachineCheck: MachineCheck{Machine: true}}
	lock, err := s.LockVerify(node.Name)
	if err != nil {
		return rep, err
	}
	defer func() { _ = lock.Close() }()
	files, err := s.ListFilesFreedOn(ctx, node.Name)
	if err != nil {
		return rep, err
	}
	if len(files) == 0 {
		stands, err := standsAgainst(ctx, s, node.Name)
		if err != nil || !stands {
			return rep, err
		}
	}
	if rep.RunID, err = s.BeginRemoteVerifyRun(ctx); err != nil {
		return rep, fmt.Errorf("record verify run: %w", err)
	}
	rep.Freed = len(files)
	verifyErr := askAboutFreed(ctx, s, node, files, &rep)
	if err := recordVerifyOutcome(ctx, s, &rep, verifyErr); err != nil {
		return rep, err
	}
	return rep, verifyErr
}

// standsAgainst reports whether an alarm or a failed check stands against name.
func standsAgainst(ctx context.Context, s *store.Store, name string) (bool, error) {
	_, err := s.GetDestinationAlarm(ctx, name)
	if err == nil {
		return true, nil
	}
	if !store.IsNotFound(err) {
		return false, fmt.Errorf("look up standing alarm for %q: %w", name, err)
	}
	history, err := s.VerifyHistory(ctx)
	_, failed := history.Standing[name]
	return failed, err
}

// askAboutFreed asks node about files, which are ordered by volume. A volume
// that node can't answer for leaves the others to be asked, and fails the pass.
func askAboutFreed(ctx context.Context, s *store.Store, node *config.Node, files []store.FreedOnWord, rep *RemoteVerifyReport) error {
	ask := HeldAsker(node)
	var failed []error
	for len(files) > 0 {
		volume := files[0].Volume
		end := slices.IndexFunc(files, func(f store.FreedOnWord) bool { return f.Volume != volume })
		if end < 0 {
			end = len(files)
		}
		for batch := range slices.Chunk(files[:end], machineBatchFiles) {
			if err := judgeHeld(ctx, s, ask, batch, rep); err != nil {
				failed = append(failed, fmt.Errorf("volume %q: %w", volume, err))
				break
			}
		}
		files = files[end:]
	}
	if len(failed) == 0 {
		failed = append(failed, s.ForgetPastFreedLosses(ctx, rep.Destination, rep.RunID))
	}
	failed = append(failed, s.DescribeFreedLosses(ctx, rep.Destination, freedLossDetail))
	return errors.Join(failed...)
}

// judgeHeld asks about batch, files of one volume, and records each answer. A
// file the machine holds, at its path or moved within the volume, has no loss.
func judgeHeld(ctx context.Context, s *store.Store, ask func(context.Context, syncproto.HeldRequest) ([]syncproto.HeldAnswer, error), batch []store.FreedOnWord, rep *RemoteVerifyReport) error {
	req := syncproto.HeldRequest{Volume: batch[0].Volume, Files: make([]syncproto.HeldFile, len(batch))}
	for i, f := range batch {
		req.Files[i] = syncproto.HeldFile{Path: f.Path, Blake3Hex: hex.EncodeToString(f.Blake3)}
	}
	answers, err := ask(ctx, req)
	if err != nil {
		return err
	}
	if len(answers) != len(batch) {
		return fmt.Errorf("it answered for %d of %d files", len(answers), len(batch))
	}
	for i, a := range answers {
		switch {
		case a.Held || a.Why == syncproto.HeldWhyMoved:
			err = s.ForgetFreedLoss(ctx, rep.Destination, batch[i], rep.RunID)
		case a.Why == syncproto.HeldWhyFreeing:
			return fmt.Errorf("%s; run `squirrel verify %s` again later", a.Why, rep.Destination)
		default:
			err = recordLostFreed(ctx, s, batch[i], a.Why, rep)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func recordLostFreed(ctx context.Context, s *store.Store, f store.FreedOnWord, why string, rep *RemoteVerifyReport) error {
	loss, recorded, err := s.RecordFreedLoss(ctx, rep.Destination, f, rep.RunID, freedLossDetail(f.Volume, f.Path, 0))
	if err != nil || !recorded {
		return err
	}
	name := freedFileName(f.Volume, f.Path)
	if loss.Acknowledged {
		rep.LostAcknowledged = append(rep.LostAcknowledged, name)
		return nil
	}
	rep.Lost = append(rep.Lost, LostFreedFile{Name: name, Why: Printable(why)})
	rep.AlarmRaised = rep.AlarmRaised || loss.Raised
	return nil
}

// lostSummary says what a pass over a machine found lost, for the run's error.
func (r RemoteVerifyReport) lostSummary() string {
	if len(r.Lost) == 0 {
		return ""
	}
	return lostSentence(r.Lost[0].Name, len(r.Lost)-1)
}
