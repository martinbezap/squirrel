package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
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

// newKey is a key file with one more key, not written yet.
type newKey struct {
	path    string
	content []byte
	file    *keys.File
	first   bool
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
	if err := confirmKit(cmd, k); err != nil {
		return err
	}
	return saveKey(cmd, s, k)
}

// prepareKey adds a key to the content of the key file in memory. It refuses
// while the file lacks a key a kit check recorded, so the new kit can't replace
// the last copy of one.
func prepareKey(cmd *cobra.Command, s *store.Store, path string) (newKey, error) {
	if file := status.InspectKeyFile(path); file.Err != nil && !errors.Is(file.Err, keys.ErrNoKey) {
		return newKey{}, errors.New(file.Trouble())
	}
	content, err := os.ReadFile(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return newKey{}, fmt.Errorf("read key file: %w", err)
	}
	var held []string
	if f, err := keys.Parse(content); err == nil {
		held = f.Fingerprints()
	}
	check, err := latestKitCheck(cmd.Context(), s)
	if err != nil {
		return newKey{}, err
	}
	if lost := check.Lacking(held); len(lost) > 0 {
		cure := "copy it back from your recovery kit to its place"
		if missing {
			cure = "save your recovery kit as that file"
		}
		return newKey{}, fmt.Errorf("no new key: %s lacks %s, which a kit check recorded, and a new kit must not replace the last copy. First %s, then run `squirrel key check`. If the kit is lost too, `squirrel key check` says what is lost",
			path, status.KeyNames(lost), cure)
	}

	next, err := keys.AddKey(content, time.Now())
	if err != nil {
		return newKey{}, err
	}
	file, err := keys.Parse(next)
	if err != nil {
		return newKey{}, err
	}
	return newKey{path: path, content: next, file: file, first: len(held) == 0}, nil
}

// confirmKit shows the kit and returns once it was pasted back. The terminal
// stays raw from before the kit appears, so no paste is ever echoed.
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
			return k.abandoned(err)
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

// abandoned adds to cause what to do with a kit whose key was not written.
func (k newKey) abandoned(cause error) error {
	if k.first {
		return fmt.Errorf("%w: no key file was written. If you already saved the kit shown, delete that entry: its key is not used", cause)
	}
	return fmt.Errorf("%w: %s is unchanged. If you already replaced your kit, copy the whole of that file into your password manager again", cause, k.path)
}

// saveKey writes the key file and records that its kit was checked.
func saveKey(cmd *cobra.Command, s *store.Store, k newKey) error {
	// A write can fail with the new file already in place, so the advice holds
	// either way.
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
