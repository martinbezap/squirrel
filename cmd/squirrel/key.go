package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
)

// newKeyCmd returns `squirrel key`, the parent of the commands that make the
// encryption key and check its recovery kit.
func newKeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Make the encryption key and check its recovery kit",
		Long: `Encrypted destinations open with the key file, key.txt beside the config
file. A copy of that file in your password manager is the recovery kit. Without
either one, nothing encrypted can be opened.`,
	}
	cmd.AddCommand(newKeyNewCmd(), newKeyCheckCmd())
	return cmd
}

// refuseKeyArguments leaves the arguments out of its error, since one may be a
// key.
func refuseKeyArguments(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return errors.New("`" + cmd.CommandPath() + "` takes no arguments: a key is never typed on a command line. If you typed one there, remove it from your shell history")
}

// refuseKeyFileInVolume keeps a key from being saved where a volume would copy
// it. Loading the config already refuses a key file that lies there.
func refuseKeyFileInVolume(cfg *config.Config) error {
	path := keys.Path(cfg.Path)
	if v := cfg.VolumeHolding(path); v != nil {
		return fmt.Errorf("the key file %s would lie in volume %q, which would copy it: move the config out of every volume and name it with --config or SQUIRREL_CONFIG", path, v.Name)
	}
	return nil
}
