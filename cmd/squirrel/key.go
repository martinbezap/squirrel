package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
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

func refuseKeyFileInVolume(cfg *config.Config) error {
	if w := status.InspectKeyFile(keys.Path(cfg.Path)).VolumeWarning(cfg); w != "" {
		return errors.New(w)
	}
	return nil
}

// keyState is what the key file and the record hold at one moment. content is nil
// when there is no key file.
type keyState struct {
	content []byte
	held    []string
	check   store.KitCheck
}

// lost names the recorded keys that the key file lacks.
func (k keyState) lost() []string { return k.check.Lacking(k.held) }

func readKeyState(ctx context.Context, s *store.Store, path string) (state keyState, err error) {
	state.content, err = os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return keyState{}, fmt.Errorf("read key file: %w", err)
	}
	if f, err := keys.Parse(state.content); err == nil {
		state.held = f.Fingerprints()
	}
	state.check, err = latestKitCheck(ctx, s)
	return state, err
}

// latestKitCheck is the newest recorded kit check, or an empty one.
func latestKitCheck(ctx context.Context, s *store.Store) (store.KitCheck, error) {
	check, err := s.LatestKitCheck(ctx)
	if store.IsNotFound(err) {
		return store.KitCheck{}, nil
	}
	return check, err
}
