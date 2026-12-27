package main

import (
	"errors"
	"fmt"
	"io"
	"os/user"
	"path"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// newVerifyAckCmd returns `squirrel verify ack <destination or machine>`: the explicit
// operator path to clear a standing verify alarm (#157, F30). It is the
// deliberate counterpart to the automatic clear a clean `squirrel verify`
// performs — for when the operator has inspected the destination and dealt
// with it. It acknowledges the lost objects, packs and freed files a finished
// verify reported, so that they raise no alarm again, and names the mirror copies
// it covers. The clear is recorded against the run that raised the alarm and tagged
// with the operator, so the audit trail shows who cleared it and when.
func newVerifyAckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ack <destination or machine>",
		Short: "Acknowledge and clear a standing verify alarm on a destination or machine",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runVerifyAck(cmd, args[0])
		},
	}
}

func runVerifyAck(cmd *cobra.Command, destName string) error {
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
		return fmt.Errorf("%q has no standing alarm to acknowledge", destName)
	case errors.Is(err, store.ErrUnreportedLoss):
		return fmt.Errorf("%q lost more since the last finished verify, so nothing was acknowledged: run `squirrel verify %s`, then `squirrel verify ack %s` again", destName, destName, destName)
	case err != nil:
		return err
	}
	var copies []store.StoredRemotePath
	for _, loss := range losses {
		if loss.Copy != nil {
			copies = append(copies, *loss.Copy)
			continue
		}
		if loss.Freed != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "verify %s: %s: lost, and now acknowledged\n",
				destName, sync.Printable(path.Join(loss.Freed.Volume, loss.Freed.Path)))
			continue
		}
		kind := "object"
		if loss.Pack {
			kind = "pack"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "verify %s: %s %x: lost, and now acknowledged\n", destName, kind, loss.Hash)
	}
	printAcknowledgedCopies(cmd.OutOrStdout(), destName, copies)
	fmt.Fprintf(cmd.OutOrStdout(), "verify %s: standing alarm acknowledged and cleared\n", destName)
	return nil
}

// printAcknowledgedCopies writes one line per mirror copy an acknowledgement
// covers, and one per path for its earlier versions.
func printAcknowledgedCopies(out io.Writer, destName string, copies []store.StoredRemotePath) {
	line := func(what string) {
		fmt.Fprintf(out, "verify %s: %s: lost, and now acknowledged\n", destName, what)
	}
	names, earlier := sync.NameLostCopies(copies)
	forEachLostCopy(names, earlier, func(name string) { line("copy " + name) }, func(versions, _ string) { line(versions) })
}

// ackOperator names who acked for the runs_audit operator column: the OS
// user when resolvable, else a generic label. Best-effort attribution for
// the audit trail, not an authorization check.
func ackOperator() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "operator"
}
