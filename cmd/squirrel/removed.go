package main

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"
)

// removedCommands says what to do instead of each command squirrel dropped,
// by the command's path below squirrel.
var removedCommands = map[string]string{
	"audit": "squirrel has no `squirrel audit`: `squirrel index` looks through a folder, `squirrel db check` checks the index, and full_index_every in [agent] reads every file on a schedule",
	"hooks": "squirrel runs no hooks and has no `squirrel hooks`: start your other tool from a timer of its own",
}

// removedCmd is the hidden command that answers for a dropped one, named by
// the last part of its path.
func removedCmd(path string) *cobra.Command {
	words := strings.Fields(path)
	return &cobra.Command{
		Use:                words[len(words)-1],
		Hidden:             true,
		DisableFlagParsing: true,
		SilenceUsage:       true,
		RunE: func(*cobra.Command, []string) error {
			return errors.New(removedCommands[path])
		},
	}
}
