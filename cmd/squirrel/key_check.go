package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"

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
	cmd       *cobra.Command
	s         *store.Store
	path      string
	encrypted []string
}

func runKeyCheck(cmd *cobra.Command) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	c := keyCheck{cmd: cmd, s: s, path: keys.Path(cfg.Path), encrypted: status.EncryptedDestinations(cfg)}
	noKey := status.InspectKeyFile(c.path).NoKey()
	kit, typed, err := c.readKit(noKey)
	if err != nil {
		return err
	}
	return c.checkAfterPaste(kit, typed, noKey)
}

// checkAfterPaste reads the key file and the record as they are now. noKey is
// what the prompt was asked for.
func (c keyCheck) checkAfterPaste(kit []byte, typed, noKey bool) error {
	file := status.InspectKeyFile(c.path)
	if trouble := file.Trouble(); trouble != "" {
		return errors.New(trouble)
	}
	check, err := c.s.LatestKitCheck(c.cmd.Context())
	if err != nil {
		return err
	}
	switch {
	case !noKey && len(bytes.TrimSpace(kit)) == 0:
		if lacking := file.LackingLine(check); lacking != "" {
			return errors.New(lacking)
		}
		return fmt.Errorf("the kit: %w; nothing is recorded. With no kit left, save the key file as a new one and check that", keys.ErrNoKey)
	case file.NoKey():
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
	runID, err := c.s.RecordKitCheck(c.cmd.Context(), nil, c.encrypted...)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.cmd.OutOrStdout(), "Recorded as run #%d: there is no key file and no kit.\n"+
		"`squirrel key new` makes a new key; push with it to an empty root.\n"+
		"Files that need a lost key can't be restored, and `offload` waits for the next\n`squirrel verify`.\n", runID)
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
	out := c.cmd.OutOrStdout()
	if diff := keys.Compare(file.Parsed, kit); !diff.Match() {
		printKitDifferences(out, c.path, diff, check)
		return errors.New("the kit and the key file differ")
	}
	runID, err := c.s.RecordKitCheck(c.cmd.Context(), file.Fingerprints, c.encrypted...)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "The kit matches %s: %s. Recorded as run #%d.\n", c.path, status.KeyNames(file.Fingerprints), runID)
	if lacking := check.Lacking(file.Fingerprints); len(lacking) > 0 {
		fmt.Fprintf(out, `Neither holds %s, which an earlier check recorded. Files that need it
can't be restored without a copy that holds it: copy it from there into the key
file and check again. `+"`offload`"+` waits for the next `+"`squirrel verify`"+`.
`, status.KeyNames(lacking))
	}
	return nil
}

func printKitDifferences(out io.Writer, path string, diff keys.Comparison, check store.KitCheck) {
	fmt.Fprintf(out, "The kit and %s differ:\n", path)
	lacks := func(holder string, fingerprints []string) {
		for _, fingerprint := range fingerprints {
			note := ""
			if slices.Contains(check.Fingerprints, fingerprint) {
				note = " (recorded by an earlier check)"
			}
			fmt.Fprintf(out, "  %s lacks key %s%s\n", holder, fingerprint, note)
		}
	}
	lacks("the kit", diff.KitLacks)
	lacks("the key file", diff.KeyFileLacks)
	if diff.KeyFileFirst != diff.KitFirst {
		fmt.Fprintf(out, "  the first key differs: %s in the key file, %s in the kit\n", diff.KeyFileFirst, diff.KitFirst)
	}
	if diff.KeyFileLast != diff.KitLast {
		fmt.Fprintf(out, "  the last key differs: %s in the key file, %s in the kit\n", diff.KeyFileLast, diff.KitLast)
	}
	fmt.Fprint(out, `Nothing is recorded. Keep both. If this is this machine's kit, copy each key that
the key file lacks into it, and put the key file's lines in the order the keys
were created, which their comments date. Then save the key file as a new kit in
your password manager and check that one.
`)
}
