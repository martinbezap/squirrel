package main

import (
	"errors"

	"github.com/spf13/cobra"
)

const recoverRemoved = "`squirrel recover` is now `squirrel restore --whole-computer`: type " +
	"`squirrel restore --whole-computer --from <destination>`, with the same flags. Nothing has been read or changed"

// newRemovedRecoverCmd answers `squirrel recover`, however it is typed, with the
// command to type instead.
func newRemovedRecoverCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:                "recover",
		Short:              recoverRemoved,
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(*cobra.Command, []string) error {
			return errors.New(recoverRemoved)
		},
	}
	cmd.SetHelpTemplate("{{.Short}}\n")
	return cmd
}
