package main

import (
	"errors"
	"fmt"
	"os/user"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/store"
)

// newVerifyAckCmd returns `squirrel verify ack <destination>`: the explicit
// operator path to clear a standing verify alarm (#157, F30). It is the
// deliberate counterpart to the automatic clear a clean `squirrel verify`
// performs — for when the operator has inspected the destination and dealt
// with it. It acknowledges the lost objects and packs a finished verify
// reported, so that they raise no alarm again. The clear is recorded against
// the run that raised the alarm and tagged with the operator, so the audit
// trail shows who cleared it and when.
func newVerifyAckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ack <destination>",
		Short: "Acknowledge and clear a standing verify alarm on a destination",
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
		return fmt.Errorf("destination %q has no standing alarm to acknowledge", destName)
	case errors.Is(err, store.ErrUnreportedLoss):
		return fmt.Errorf("destination %q lost more since the last finished verify, so nothing was acknowledged: run `squirrel verify %s`, then `squirrel verify ack %s` again", destName, destName, destName)
	case err != nil:
		return err
	}
	for _, loss := range losses {
		kind := "object"
		if loss.Pack {
			kind = "pack"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "verify %s: %s %x: lost, and now acknowledged\n", destName, kind, loss.Hash)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "verify %s: standing alarm acknowledged and cleared\n", destName)
	return nil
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
