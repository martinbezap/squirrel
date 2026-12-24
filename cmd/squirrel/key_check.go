package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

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

// keyCheck is one run of `squirrel key check`.
type keyCheck struct {
	cmd  *cobra.Command
	s    *store.Store
	path string
	// last is the newest recorded check, empty when there is none.
	last store.KitCheck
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
	_, err = os.Stat(c.path)
	saidMissing := errors.Is(err, fs.ErrNotExist)
	kit, typed, err := c.readKit(saidMissing)
	if err != nil {
		return err
	}
	// Only the prompt for a missing key file says what an empty paste records.
	if !saidMissing && len(bytes.TrimSpace(kit)) == 0 {
		return fmt.Errorf("the kit: %w; nothing is recorded", keys.ErrNoKey)
	}
	return c.judge(kit, typed)
}

// judge reads the key file and the record, which may both have changed while
// the command waited for the kit.
func (c keyCheck) judge(kit []byte, typed bool) error {
	if trouble := status.InspectKeyFile(c.path).Trouble(); trouble != "" {
		return errors.New(trouble)
	}
	keyFile, err := keys.Read(c.path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if c.last, err = latestKitCheck(c.cmd.Context(), c.s); err != nil {
		return err
	}
	if missing {
		return c.withoutKeyFile(kit, typed)
	}
	return c.compare(keyFile, kit)
}

// readKit reads a kit from standard input. typed is true when it came from a
// terminal.
func (c keyCheck) readKit(missing bool) (kit []byte, typed bool, err error) {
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
	if missing {
		prompt = fmt.Sprintf("There is no key file at %s. Paste your recovery kit, then press Ctrl-D.\nCtrl-D with nothing pasted records that every key is lost. Ctrl-C gives up.\n", c.path)
	}
	fmt.Fprint(rawWriter{c.cmd.ErrOrStderr()}, prompt)
	kit, err = readInterruptibly(c.cmd.Context(), in, readTypedKit)
	return kit, true, err
}

// withoutKeyFile records that every key is lost when there is no kit either. It
// takes that only from a terminal, since a tool that fails gives a pipe nothing.
func (c keyCheck) withoutKeyFile(kit []byte, typed bool) error {
	if len(bytes.TrimSpace(kit)) > 0 {
		return c.kitWithoutKeyFile(kit)
	}
	if !typed {
		return errors.New("the pipe gave nothing, so nothing is recorded: check that your password manager's tool works. If the key file and the kit are both lost, run `squirrel key check` in a terminal and press Ctrl-D without pasting")
	}
	runID, err := c.s.RecordKitCheck(c.cmd.Context(), nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.cmd.OutOrStdout(), "With no key file and no kit, everything encrypted so far is lost: nothing can open it.\n"+
		"Recorded as run #%d.\n"+
		"`squirrel key new` makes a new key; push with it to an empty root.\n"+
		"If you do find the kit, save it as %s and run `squirrel key check`.\n", runID, c.path)
	return nil
}

// kitWithoutKeyFile says what to do with a kit that has no key file to compare
// with. A kit that lacks a recorded key is saved only when no copy holds it.
func (c keyCheck) kitWithoutKeyFile(content []byte) error {
	kit, err := keys.Parse(content)
	if err != nil {
		return fmt.Errorf("the kit: %w; nothing is recorded", err)
	}
	lost := c.last.Lacking(kit.Fingerprints())
	if len(lost) == 0 {
		return fmt.Errorf("there is no key file to compare with: save the kit as %s, readable only by you, then run `squirrel key check` again", c.path)
	}
	fallback := ""
	if len(lost) < len(c.last.Fingerprints) {
		fallback = fmt.Sprintf(". If no copy holds it, save this one as %s and check again: that records what is lost", c.path)
	}
	return fmt.Errorf("there is no key file, and the kit lacks %s, which a kit check recorded: it is an older copy or another machine's. Paste a copy that holds it%s", status.KeyNames(lost), fallback)
}

// compare records the check when the kit matches the key file, and otherwise
// says how they differ.
func (c keyCheck) compare(keyFile *keys.File, content []byte) error {
	kit, err := keys.Parse(content)
	if err != nil {
		return fmt.Errorf("the kit: %w; nothing is recorded", err)
	}
	held := keyFile.Fingerprints()
	lost := c.last.Lacking(held)
	out := c.cmd.OutOrStdout()
	if diff := keys.Compare(keyFile, kit); !diff.Match() {
		printKitDifferences(out, c.path, diff, lost, len(diff.KitLacks) == len(held))
		return errors.New("the kit and the key file differ; nothing is recorded")
	}
	if foreign := status.ForeignKeyWarning(c.path, held, c.last); foreign != "" {
		return fmt.Errorf("nothing is recorded: %s", foreign)
	}
	runID, err := c.s.RecordKitCheck(c.cmd.Context(), held)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "The kit matches %s: %s. Recorded as run #%d.\n", c.path, status.KeyNames(held), runID)
	if len(lost) > 0 {
		fmt.Fprintf(out, `Neither holds %s, which an earlier check recorded: the files written
with it are lost. If another copy of your kit holds it, copy it into the key
file and check again.
`, status.KeyNames(lost))
	}
	return nil
}

// printKitDifferences names every difference and the one step that loses
// nothing: a kit is only overwritten when the key file holds all it holds.
func printKitDifferences(out io.Writer, path string, diff keys.Comparison, lost []string, noneShared bool) {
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
	if noneShared {
		fmt.Fprintln(out, "They share no key: one of them belongs to another machine. Change neither.")
		return
	}
	switch {
	case len(diff.KeyFileLacks) > 0:
		fmt.Fprintf(out, "Copy what the key file lacks from the kit into %s, in its place.\nLeave the kit as it is until then.\n", path)
	case len(lost) > 0:
		fmt.Fprintf(out, `The key file lacks %s, which an earlier check recorded, and so does
this kit. Leave every copy of the kit as it is, and copy the key into %s
from one that holds it. If none does, copy the key file into your password
manager and check again: that records the key as lost.
`, status.KeyNames(lost), path)
	case len(diff.KitLacks) > 0:
		fmt.Fprintf(out, "Copy the whole of %s into your password manager again.\n", path)
	default:
		fmt.Fprint(out, "Both hold the same keys in another order. The first key names every file and the last\nencrypts new ones: put the lines back in the order the keys were created, which their\ncomments date.\n")
	}
	fmt.Fprintln(out, "Then run `squirrel key check` again.")
}
