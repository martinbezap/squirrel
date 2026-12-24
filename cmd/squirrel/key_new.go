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
the new key goes after the old ones and the new kit replaces the old one.

It runs only in a terminal.`,
		Args: refuseKeyArguments,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runKeyNew(cmd)
		},
	}
}

type newKey struct {
	path       string
	oldContent []byte
	content    []byte
	file       *keys.File
	first      bool
}

func runKeyNew(cmd *cobra.Command) error {
	if !isTerminal(cmd.InOrStdin()) || !isTerminal(cmd.OutOrStdout()) {
		return errors.New("`squirrel key new` runs only in a terminal: it shows the recovery kit and waits for you to paste it back")
	}
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	if err := refuseKeyFileInVolume(cfg); err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	k, err := prepareKey(cmd, s, keys.Path(cfg.Path))
	if err != nil {
		return err
	}
	if err := confirmKit(cmd, s, k); err != nil {
		return err
	}
	if err := k.stillCurrent(cmd.Context(), s); err != nil {
		return err
	}
	return saveKey(cmd, s, k)
}

func prepareKey(cmd *cobra.Command, s *store.Store, path string) (newKey, error) {
	if file := status.InspectKeyFile(path); file.Err != nil && !errors.Is(file.Err, keys.ErrNoKey) {
		return newKey{}, errors.New(file.Trouble())
	}
	state, err := readKeyState(cmd.Context(), s, path)
	if err != nil {
		return newKey{}, err
	}
	if foreign := status.ForeignKeyWarning(path, state.held, state.check); foreign != "" {
		return newKey{}, fmt.Errorf("no new key: %s", foreign)
	}
	if lost := state.lost(); len(lost) > 0 {
		cure := "copy it back from your recovery kit to its place"
		if len(state.content) == 0 {
			cure = "save your recovery kit as that file"
		}
		return newKey{}, fmt.Errorf("no new key: %s lacks %s, which a kit check recorded, and a new kit must not replace the last copy. First %s, then run `squirrel key check`. If the kit is lost too, `squirrel key check` says what is lost",
			path, status.KeyNames(lost), cure)
	}

	next, err := keys.AddKey(state.content, time.Now())
	if err != nil {
		return newKey{}, err
	}
	file, err := keys.Parse(next)
	if err != nil {
		return newKey{}, err
	}
	return newKey{path: path, oldContent: state.content, content: next, file: file, first: len(file.Fingerprints()) == 1}, nil
}

func confirmKit(cmd *cobra.Command, s *store.Store, k newKey) error {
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
			return k.abandoned(cmd.Context(), s, err)
		}
		problem := pasteProblem(k.file, pasted)
		if problem == "" {
			return nil
		}
		fmt.Fprintf(out, "\nThat is not the kit shown above: %s. Nothing is written yet.\n", problem)
	}
}

func showKit(out io.Writer, k newKey) {
	if k.first {
		fmt.Fprintf(out, `This is your recovery kit, all of what %s will hold. Store it as a new
entry in your password manager. If you already have a recovery kit, press
Ctrl-C and save that one as the key file instead.
`, k.path)
	} else {
		fmt.Fprintf(out, `This is your new recovery kit: your keys so far and the new one. Replace the
kit in your password manager with it.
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
	state, err := readKeyState(ctx, s, k.path)
	switch {
	case err != nil:
		return k.abandoned(ctx, s, err)
	case len(state.lost()) > 0:
		return k.abandoned(ctx, s, fmt.Errorf("a kit check recorded %s, which %s lacks", status.KeyNames(state.lost()), k.path))
	case !bytes.Equal(state.content, k.oldContent):
		return k.abandoned(ctx, s, fmt.Errorf("%s changed while the command waited", k.path))
	}
	return nil
}

func (k newKey) abandoned(ctx context.Context, s *store.Store, cause error) error {
	if k.first {
		return fmt.Errorf("%w: no key was written. If you already saved the kit shown, delete that entry: its key is not used", cause)
	}
	if state, err := readKeyState(context.WithoutCancel(ctx), s, k.path); err != nil || len(state.lost()) > 0 {
		return fmt.Errorf("%w: no key was written. If you already replaced your kit, take the earlier one back from your password manager's history: it may hold keys that %s lacks. Then run `squirrel key check`", cause, k.path)
	}
	return fmt.Errorf("%w: no key was written. If you already replaced your kit, copy the whole of %s into your password manager again", cause, k.path)
}

func saveKey(cmd *cobra.Command, s *store.Store, k newKey) error {
	if err := keys.Write(k.path, k.content); err != nil {
		return fmt.Errorf("%w. Keep the kit you saved and run `squirrel key check`: it says whether the key file holds its keys", err)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "\nThe paste matches. The key is written to %s.\n", k.path)
	runID, err := s.RecordKitCheck(cmd.Context(), k.file.Fingerprints())
	if err != nil {
		return fmt.Errorf("the key is written, but the kit check was not recorded: %w. Run `squirrel key check`", err)
	}
	fmt.Fprintf(out, "Recorded as run #%d.\n\n", runID)
	keep := "Keep this kit in your password manager"
	if !k.first {
		keep = "Keep the new kit in your password manager in place of the old one"
	}
	fmt.Fprintf(out, `%s.
Beside it, keep the config file, the server login, the host key line and every
{ env = … } secret. If the kit and %s are both lost, nothing encrypted can ever be opened.
`, keep, k.path)
	return nil
}
