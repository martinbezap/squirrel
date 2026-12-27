package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/user"
	"path"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// newVerifyClearAlarmCmd returns `squirrel verify clear-alarm <destination or
// machine>`: the explicit operator path to end a standing verify alarm (#157,
// F30). It is the deliberate counterpart to the automatic clear a clean
// `squirrel verify` performs — for when the operator has inspected the place and
// dealt with it. The lost objects, packs and freed files a finished verify
// reported raise no alarm again, and the mirror copies it covers are named. The
// clear is recorded against the run that raised the alarm and tagged with the
// operator, so the audit trail shows who cleared it and when.
func newVerifyClearAlarmCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "clear-alarm <destination or machine>",
		Short: "End the standing alarm of a destination or machine",
		Long: `End the red alarm of one destination or machine, for copies that you don't need
there because the file is safe elsewhere. It accepts no loss of a file: a file
without any copy stays amber until it has a tombstone, see "squirrel
tombstone".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runVerifyClearAlarm(cmd, args[0])
		},
	}
}

func runVerifyClearAlarm(cmd *cobra.Command, destName string) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	losses, err := s.AcknowledgeDestinationAlarm(cmd.Context(), destName, ackOperator())
	switch {
	case store.IsNotFound(err):
		return fmt.Errorf("%q has no standing alarm to clear", destName)
	case errors.Is(err, store.ErrUnreportedLoss):
		return fmt.Errorf("%q lost more since the last finished verify, so its alarm was not cleared: run `squirrel verify %s`, then `squirrel verify clear-alarm %s` again", destName, destName, destName)
	case err != nil:
		return err
	}
	printClearedLosses(cmd.OutOrStdout(), destName, losses)
	fmt.Fprintf(cmd.OutOrStdout(), "%s is no longer in alarm. A new loss there raises the alarm again.\n", destName)
	return printNextCheck(cmd.Context(), cmd.OutOrStdout(), s, cfg, destName)
}

// printClearedLosses writes one line per thing lost that the clear covers, and
// for mirror copies one per path for its earlier versions.
func printClearedLosses(out io.Writer, destName string, losses []store.AcknowledgedLoss) {
	line := func(what string) { fmt.Fprintf(out, "%s: %s is lost there\n", destName, what) }
	var copies []store.StoredRemotePath
	for _, loss := range losses {
		switch {
		case loss.Copy != nil:
			copies = append(copies, *loss.Copy)
		case loss.Freed != nil:
			line(sync.Printable(path.Join(loss.Freed.Volume, loss.Freed.Path)))
		case loss.Pack:
			line(fmt.Sprintf("pack %x", loss.Hash))
		default:
			line(fmt.Sprintf("object %x", loss.Hash))
		}
	}
	names, earlier := sync.NameLostCopies(copies)
	forEachLostCopy(names, earlier, line, func(versions, _ string) { line(versions) })
}

// printNextCheck says that the line of a failed check stays in status until the
// next one, where this config can run one.
func printNextCheck(ctx context.Context, out io.Writer, s *store.Store, cfg *config.Config, destName string) error {
	history, err := s.VerifyHistory(ctx)
	if err != nil {
		return err
	}
	destination := cfg.Destinations[destName]
	runs := cfg.Nodes[destName] != nil || destination != nil && destination.Verifiable()
	if _, failed := history.Standing[destName]; !failed || !runs {
		return nil
	}
	agent := ""
	if cfg.VerifyCadences()[destName] > 0 {
		agent = ", or leave it to the agent"
	}
	fmt.Fprintf(out, "Its line in `squirrel status` stays amber until the next check: run `squirrel verify %s`%s.\n", destName, agent)
	return nil
}

// ackOperator names who is at the keyboard for the audit trail: the OS user
// when resolvable, else a generic label. Best-effort attribution, not an
// authorization check.
func ackOperator() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "operator"
}
