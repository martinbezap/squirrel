package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// newKeyNewCmd returns `squirrel key new`.
func newKeyNewCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "new",
		Short: "Make a key, and write it once its recovery kit is pasted back",
		Long: `Make a new key. The command shows the recovery kit, which is the whole new
content of the key file, waits for you to paste it back from your password
manager, and writes the key file only when the paste matches. With a key file,
the new key goes after the old ones.

It runs only in a terminal.`,
		Args: refuseKeyArguments,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runKeyNew(cmd)
		},
	}
}

type newKey struct {
	encrypted  []string
	path       string
	oldContent []byte
	content    []byte
	file       *keys.File
}

func runKeyNew(cmd *cobra.Command) error {
	if !isTerminal(cmd.InOrStdin()) || !isTerminal(cmd.OutOrStdout()) {
		return errors.New("`squirrel key new` runs only in a terminal: it shows the recovery kit and waits for you to paste it back")
	}
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	path := keys.Path(cfg.Path)
	if v := cfg.VolumeHolding(path); v != nil {
		return fmt.Errorf("the key file %s would lie in volume %q, which would copy it: move the config out of every volume and name it with --config or SQUIRREL_CONFIG", path, v.Name)
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	k, err := prepareKey(cmd, s, path)
	if err != nil {
		return err
	}
	k.encrypted = status.EncryptedDestinations(cfg)
	if err := confirmKit(cmd, k); err != nil {
		return err
	}
	if err := k.stillCurrent(cmd.Context(), s); err != nil {
		return err
	}
	return saveKey(cmd, s, k)
}

func prepareKey(cmd *cobra.Command, s *store.Store, path string) (newKey, error) {
	file := status.InspectKeyFile(path)
	if trouble := file.Trouble(); trouble != "" {
		return newKey{}, errors.New(trouble)
	}
	check, err := s.LatestKitCheck(cmd.Context())
	if err != nil {
		return newKey{}, err
	}
	if lacking := file.LackingLine(check); lacking != "" {
		return newKey{}, errors.New("no new key: " + lacking)
	}

	next, err := keys.AddKey(file.Content, time.Now())
	if err != nil {
		return newKey{}, err
	}
	parsed, err := keys.Parse(next)
	if err != nil {
		return newKey{}, err
	}
	return newKey{path: path, oldContent: file.Content, content: next, file: parsed}, nil
}

func confirmKit(cmd *cobra.Command, k newKey) error {
	in := cmd.InOrStdin()
	restore, err := makeRaw(in)
	if err != nil {
		return err
	}
	defer restore()
	out := rawWriter{cmd.OutOrStdout()}
	showKit(out, k)
	for {
		fmt.Fprint(out, "\nPaste the kit from your password manager, then press Ctrl-D (Ctrl-C gives up).\nThe paste is not shown.\n")
		pasted, err := readInterruptibly(cmd.Context(), in, readTypedKit)
		if err != nil {
			return abandoned(err)
		}
		problem := pasteProblem(k.file, pasted)
		if problem == "" {
			return nil
		}
		fmt.Fprintf(out, "\nThat is not the kit shown above: %s. Nothing is written yet.\n", problem)
	}
}

func showKit(out io.Writer, k newKey) {
	fmt.Fprintf(out, `This is your recovery kit, all of what %s will hold. Store it in your
password manager as a new entry, and keep the entries you have.
`, k.path)
	if len(k.file.Fingerprints()) == 1 {
		fmt.Fprint(out, `If you already have a recovery kit, press Ctrl-C and save that one as the key
file instead.
`)
	}
	fmt.Fprintf(out, "\n%s", k.content)
}

// pasteProblem says why pasted is not the kit of want, or "" when it is.
func pasteProblem(want *keys.File, pasted []byte) string {
	kit, err := keys.Parse(pasted)
	switch {
	case err != nil:
		return err.Error()
	case !keys.Compare(want, kit).Match():
		return "it holds other keys"
	}
	return ""
}

func (k newKey) stillCurrent(ctx context.Context, s *store.Store) error {
	file := status.InspectKeyFile(k.path)
	check, err := s.LatestKitCheck(ctx)
	if err != nil {
		return abandoned(err)
	}
	if file.Trouble() != "" || !bytes.Equal(file.Content, k.oldContent) {
		return abandoned(fmt.Errorf("%s changed while the command waited", k.path))
	}
	if lacking := check.Lacking(file.Fingerprints); len(lacking) > 0 {
		return abandoned(fmt.Errorf("a kit check recorded %s, which %s lacks", status.KeyNames(lacking), k.path))
	}
	return nil
}

func abandoned(cause error) error {
	return fmt.Errorf("%w: no key was written, so the new key in the kit shown is not used", cause)
}

func saveKey(cmd *cobra.Command, s *store.Store, k newKey) error {
	if err := keys.Write(k.path, k.content); err != nil {
		return fmt.Errorf("%w. Keep the kit you saved and run `squirrel key check`: it says whether the key file holds its keys", err)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "\nThe paste matches. The key is written to %s.\n", k.path)
	runID, err := s.RecordKitCheck(cmd.Context(), k.file.Fingerprints(), k.encrypted...)
	if err != nil {
		return fmt.Errorf("the key is written, but the kit check was not recorded: %w. Run `squirrel key check`", err)
	}
	fmt.Fprintf(out, "Recorded as run #%d.\n\n", runID)
	fmt.Fprintf(out, `Keep this kit in your password manager.
Beside it, keep the config file, the server login, the host key line and every
{ env = … } secret. If the kit and %s are both lost, nothing encrypted can ever be opened.
`, k.path)
	return nil
}
