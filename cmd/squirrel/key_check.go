package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// newKeyCheckCmd returns `squirrel key check`.
func newKeyCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Compare your recovery kit with the key file",
		Long: `Compare the recovery kit with the key file, both ways. The kit is read from
standard input: paste it in a terminal and press Ctrl-D, or pipe it from your
password manager's tool. A match is recorded.`,
		Args: refuseKeyArguments,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runKeyCheck(cmd)
		},
	}
}

type keyCheck struct {
	cmd  *cobra.Command
	s    *store.Store
	path string
}

func runKeyCheck(cmd *cobra.Command) error {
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
	c := keyCheck{cmd: cmd, s: s, path: keys.Path(cfg.Path)}
	noKey := status.InspectKeyFile(c.path).NoKey()
	kit, typed, err := c.readKit(noKey)
	if err != nil {
		return err
	}
	if !noKey && len(bytes.TrimSpace(kit)) == 0 {
		return c.nothingPasted()
	}
	return c.checkAfterPaste(kit, typed)
}

// nothingPasted answers an empty paste over a key file that was there when
// the command asked for it.
func (c keyCheck) nothingPasted() error {
	check, err := c.s.LatestKitCheck(c.cmd.Context())
	if err != nil {
		return err
	}
	file := status.InspectKeyFile(c.path)
	if line := cmp.Or(file.Trouble(), file.LackingLine(check)); line != "" {
		return errors.New(line)
	}
	return fmt.Errorf("the kit: %w; nothing is recorded. With no kit left, save the key file as a new one and check that", keys.ErrNoKey)
}

func (c keyCheck) checkAfterPaste(kit []byte, typed bool) error {
	file := status.InspectKeyFile(c.path)
	if trouble := file.Trouble(); trouble != "" {
		return errors.New(trouble)
	}
	check, err := c.s.LatestKitCheck(c.cmd.Context())
	if err != nil {
		return err
	}
	if file.NoKey() {
		return c.withoutKeyFile(check, kit, typed)
	}
	return c.compare(file, check, kit)
}

func (c keyCheck) readKit(noKey bool) (kit []byte, typed bool, err error) {
	in := c.cmd.InOrStdin()
	if !isTerminal(in) {
		kit, err = readInterruptibly(c.cmd.Context(), in, readPipedKit)
		return kit, false, err
	}
	restore, err := makeRaw(in)
	if err != nil {
		return nil, true, err
	}
	defer restore()
	prompt := "Paste the recovery kit from your password manager, then press Ctrl-D (Ctrl-C gives up).\nThe paste is not shown.\n"
	if noKey {
		prompt = fmt.Sprintf("There is no key at %s. Paste your recovery kit, then press Ctrl-D.\nCtrl-D with nothing pasted records that there is no kit either. Ctrl-C gives up.\n", c.path)
	}
	fmt.Fprint(rawWriter{c.cmd.ErrOrStderr()}, prompt)
	kit, err = readInterruptibly(c.cmd.Context(), in, readTypedKit)
	return kit, true, err
}

func (c keyCheck) withoutKeyFile(check store.KitCheck, kit []byte, typed bool) error {
	if len(bytes.TrimSpace(kit)) > 0 {
		return c.kitWithoutKeyFile(check, kit)
	}
	if !typed {
		return errors.New("the pipe gave nothing, so nothing is recorded: check that your password manager's tool works. With neither a key file nor a kit, run `squirrel key check` in a terminal and press Ctrl-D")
	}
	runID, err := c.s.RecordKitCheck(c.cmd.Context(), nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.cmd.OutOrStdout(), "Recorded as run #%d: there is no key file and no kit.\n"+
		"Without them, nothing encrypted so far can be opened.\n"+
		"`squirrel key new` makes a new key; push with it to an empty root.\n"+
		"If you do find the kit or a copy of the key file, save it as %s and run `squirrel key check`.\n", runID, c.path)
	return nil
}

func (c keyCheck) kitWithoutKeyFile(check store.KitCheck, content []byte) error {
	kit, err := keys.Parse(content)
	if err != nil {
		return fmt.Errorf("the kit: %w; nothing is recorded", err)
	}
	advice := fmt.Sprintf("save the kit as %s, readable only by you, then run `squirrel key check` again", c.path)
	if lacking := check.Lacking(kit.Fingerprints()); len(lacking) > 0 {
		advice = fmt.Sprintf("the kit lacks %s, which a kit check recorded: look for a copy that holds it. If there is none, %s", status.KeyNames(lacking), advice)
	}
	return errors.New("there is no key file to compare with: " + advice)
}

func (c keyCheck) compare(file status.KeyFile, check store.KitCheck, content []byte) error {
	kit, err := keys.Parse(content)
	if err != nil {
		return fmt.Errorf("the kit: %w; nothing is recorded", err)
	}
	keyFile, err := keys.Parse(file.Content)
	if err != nil {
		return fmt.Errorf("key file %s: %w", c.path, err)
	}
	out := c.cmd.OutOrStdout()
	if diff := keys.Compare(keyFile, kit); !diff.Match() {
		printKitDifferences(out, c.path, diff)
		fmt.Fprintln(out, mismatchAdvice(file, check, kit.Fingerprints(), diff))
		return errors.New("the kit and the key file differ; nothing is recorded")
	}
	runID, err := c.s.RecordKitCheck(c.cmd.Context(), file.Fingerprints)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "The kit matches %s: %s. Recorded as run #%d.\n", c.path, status.KeyNames(file.Fingerprints), runID)
	if lacking := check.Lacking(file.Fingerprints); len(lacking) > 0 {
		fmt.Fprintf(out, `Neither holds %s, which an earlier check recorded. What was encrypted with
it opens only with a copy that holds it: copy it from there into the key file
and check again.
`, status.KeyNames(lacking))
	}
	return nil
}

func printKitDifferences(out io.Writer, path string, diff keys.Comparison) {
	fmt.Fprintf(out, "The kit and %s differ:\n", path)
	for _, fingerprint := range diff.KitLacks {
		fmt.Fprintf(out, "  the kit lacks key %s\n", fingerprint)
	}
	for _, fingerprint := range diff.KeyFileLacks {
		fmt.Fprintf(out, "  the key file lacks key %s\n", fingerprint)
	}
	if diff.KeyFileFirst != diff.KitFirst {
		fmt.Fprintf(out, "  the first key differs: %s in the key file, %s in the kit\n", diff.KeyFileFirst, diff.KitFirst)
	}
	if diff.KeyFileLast != diff.KitLast {
		fmt.Fprintf(out, "  the last key differs: %s in the key file, %s in the kit\n", diff.KeyFileLast, diff.KitLast)
	}
}

// mismatchAdvice says how to reach a match without taking a key from the key
// file or from any kit.
func mismatchAdvice(file status.KeyFile, check store.KitCheck, kit []string, diff keys.Comparison) string {
	noneShared := len(diff.KitLacks) == len(file.Fingerprints)
	recorded := check.Fingerprints
	if noneShared && (len(recorded) == 0 || len(check.Lacking(kit)) > 0) {
		advice := "They share no key, and this may be the kit of another machine: change neither.\n"
		if len(recorded) > 0 {
			advice += "A check recorded " + status.KeyNames(recorded) + ".\n"
		}
		return advice + "Check with another copy of your kit. If there is none, save the key file as a new\nkit and run `squirrel key check` with that."
	}
	if lacking := file.LackingLine(check); lacking != "" {
		return lacking
	}
	return fmt.Sprintf(`Put each key that %s lacks into it from the kit, with the lines in the order the
keys were created, which their comments date. Then save a copy of the file in your
password manager as a new kit, and run `+"`squirrel key check`"+` with that.`, file.Path)
}
