package main

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"
)

// removedCommands says what to do instead of each command squirrel dropped,
// by the command's path below squirrel.
var removedCommands = map[string]string{
	"audit":                     "squirrel has no `squirrel audit`: `squirrel index` looks through a folder, `squirrel db check` checks the index, and full_index_every in [agent] reads every file on a schedule",
	"hooks":                     "squirrel runs no hooks and has no `squirrel hooks`: start your other tool from a timer of its own",
	"peer-sync":                 "squirrel has no `squirrel peer-sync` commands: `squirrel runs` lists every sync, and the agent asks other machines by itself",
	"peer-sync history":         "squirrel has no `squirrel peer-sync history`: `squirrel runs` lists every sync with its time and result",
	"peer-sync pull-durability": "squirrel has no `squirrel peer-sync pull-durability`: the agent asks other machines by itself, after each sync to them and every pull_durability_every",
	"recover":                   "squirrel has no `squirrel recover`: `squirrel restore --whole-computer --from <destination>` does the same, with the same flags. Nothing has been read or changed",
}

func removedPeerSyncCmd() *cobra.Command {
	cmd := removedCmd("peer-sync")
	cmd.AddCommand(removedCmd("peer-sync history"), removedCmd("peer-sync pull-durability"))
	return cmd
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
