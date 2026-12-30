package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// newVerifyCmd returns the `squirrel verify [<destination or machine>]` cobra
// command: ask a machine about the files freed on its word, or
// re-check what squirrel recorded storing on a destination, each
// object and pack against the fingerprint captured when it landed. A match
// stamps the artifact verified; one without a fingerprint stays pending. A
// mismatch or a missing artifact is potential corruption or tampering: it is
// reported per artifact and fails the command. The artifact loses its verified
// mark, while the destination and the recorded fingerprint stay as they are
// for the operator to inspect. A loss whose alarm `verify clear-alarm` ended is
// named and fails nothing.
func newVerifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify [<destination or machine>]",
		Short: "Re-check recorded offsite copies, and the files offloaded on a machine's word",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			destName := ""
			if len(args) == 1 {
				destName = args[0]
			}
			return runVerify(cmd, destName)
		},
	}
	cmd.AddCommand(newVerifyClearAlarmCmd())
	return cmd
}

func runVerify(cmd *cobra.Command, destName string) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	names, err := verifyTargetNames(cfg, destName)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	out := cmd.OutOrStdout()
	var anyFailed, anyRefused bool
	for _, name := range names {
		rep, err := verifyByName(cmd.Context(), s, cfg, name)
		printVerifyReport(out, cmd.ErrOrStderr(), rep, err)
		switch {
		case errors.Is(err, store.ErrVerifyRunning):
			anyRefused = true
		case err != nil || !rep.Clean():
			anyFailed = true
		}
	}
	switch {
	case anyFailed:
		return fmt.Errorf("one or more destinations or machines failed verification")
	case anyRefused:
		return fmt.Errorf("one or more destinations or machines were not checked")
	}
	return nil
}

// verifyByName checks the destination or machine that cfg declares as name.
func verifyByName(ctx context.Context, s *store.Store, cfg *config.Config, name string) (sync.RemoteVerifyReport, error) {
	if node := cfg.Nodes[name]; node != nil {
		return sync.VerifyMachine(ctx, s, node)
	}
	return sync.VerifyRemote(ctx, s, cfg.Destinations[name])
}

// verifyTargetNames resolves the verification subjects in deterministic
// order: an explicit destination or machine (validated to exist), or every
// destination and every machine in config.
func verifyTargetNames(cfg *config.Config, destName string) ([]string, error) {
	if destName != "" {
		if _, ok := cfg.Nodes[destName]; ok {
			return []string{destName}, nil
		}
		if _, ok := cfg.Destinations[destName]; !ok {
			return nil, fmt.Errorf("unknown destination %q (declare it, or a machine under [nodes], in %s)", destName, cfg.Path)
		}
		return []string{destName}, nil
	}
	names := slices.Collect(maps.Keys(cfg.Nodes))
	names = slices.AppendSeq(names, maps.Keys(cfg.Destinations))
	if len(names) == 0 {
		return nil, fmt.Errorf("no destinations and no machines declared in %s: verify covers local and sftp destinations, and machines under [nodes]", cfg.Path)
	}
	sort.Strings(names)
	return names, nil
}

// printVerifyReport renders one destination's pass: a loud stderr line
// per missing or mismatched object or pack, then the summary counters,
// then the standing-alarm transition this pass caused (#157, F30).
func printVerifyReport(out, errOut io.Writer, rep sync.RemoteVerifyReport, runErr error) {
	if rep.Machine {
		printMachineReport(out, errOut, rep, runErr)
		return
	}
	printVerifyFailures(errOut, "object", rep, rep.Missing, rep.Mismatched)
	printVerifyFailures(errOut, "pack", rep, rep.PacksMissing, rep.PackMismatched)
	printMirrorFailures(errOut, rep)
	printLackedKeys(errOut, rep)
	printRetiredChecksums(errOut, rep)
	printStillLost(out, "object", rep, rep.Acknowledged)
	printStillLost(out, "pack", rep, rep.PacksAcknowledged)
	if rep.PathsBack > 0 {
		fmt.Fprintf(out, "verify %s: copies recorded as lost that are back: %d\n", rep.Destination, rep.PathsBack)
	}
	if runErr != nil {
		fmt.Fprintf(errOut, "verify %s: %v\n", rep.Destination, runErr)
		printVerifyAlarmTransition(out, errOut, rep)
		return
	}
	if rep.PathsLost > 0 {
		fmt.Fprintf(out, "verify %s: no stored copy to verify; copies recorded as lost: %d\n", rep.Destination, rep.PathsLost)
		printVerifyAlarmTransition(out, errOut, rep)
		return
	}
	if rep.Paths > 0 || len(rep.PathsMissing) > 0 {
		fmt.Fprintf(out, "verify %s: run=%d copies=%d reread=%d changed=%d missing=%d unchecked=%d hashed=%d\n",
			rep.Destination, rep.RunID, rep.Paths, rep.PathsReread, len(rep.PathsChanged), len(rep.PathsMissing), rep.Unchecked, rep.PathsHashed)
		printVerifyAlarmTransition(out, errOut, rep)
		return
	}
	if rep.Objects == 0 && rep.Packs == 0 {
		fmt.Fprintf(out, "verify %s: nothing recorded to verify\n", rep.Destination)
		printVerifyAlarmTransition(out, errOut, rep)
		return
	}
	fmt.Fprintf(out, "verify %s: run=%d objects=%d verified=%d pending=%d mismatched=%d missing=%d unrecorded=%d packs=%d packs_verified=%d packs_pending=%d packs_mismatched=%d packs_missing=%d unchecked=%d lacking_key=%d still_lost=%d\n",
		rep.Destination, rep.RunID, rep.Objects, rep.Verified, rep.Pending,
		len(rep.Mismatched), len(rep.Missing), rep.Unrecorded,
		rep.Packs, rep.PacksVerified, rep.PacksPending,
		len(rep.PackMismatched), len(rep.PacksMissing), rep.Unchecked, rep.LackingKey,
		len(rep.Acknowledged)+len(rep.PacksAcknowledged))
	printVerifyAlarmTransition(out, errOut, rep)
}

// printVerifyAlarmTransition surfaces the standing-alarm change this pass
// made: a raised alarm shouts on stderr with how to end it, an auto-cleared
// alarm is a quiet confidence line on stdout, and one a clean pass leaves
// standing says how to clear it.
func printVerifyAlarmTransition(out, errOut io.Writer, rep sync.RemoteVerifyReport) {
	if rep.AlarmRaised {
		fmt.Fprintf(errOut, "ALARM %s: this check found copies that are gone, changed or without their key. The alarm ends once they are back and `squirrel verify %s` finds them.\n"+
			"If they will not come back: `squirrel tombstone <volume>` lists the offloaded files without a proven copy and says how to accept that they are gone, and `squirrel verify clear-alarm %s` ends the alarm for files that are safe elsewhere.\n",
			rep.Destination, rep.Destination, rep.Destination)
	}
	if rep.AlarmCleared {
		fmt.Fprintf(out, "verify %s: standing alarm cleared by this clean pass\n", rep.Destination)
	}
	if rep.AlarmKept != "" {
		fmt.Fprintf(out, "verify %s: standing alarm stays: %s; run `squirrel verify clear-alarm %s` once you have dealt with it\n",
			rep.Destination, rep.AlarmKept, rep.Destination)
	}
}

// printLackedKeys writes the one stderr line for the recorded files that need
// a key the key file lacks.
func printLackedKeys(errOut io.Writer, rep sync.RemoteVerifyReport) {
	if rep.LackingKey == 0 {
		return
	}
	fmt.Fprintf(errOut, "error: %d file(s) or pack(s) on %q need %s, which the key file lacks. Copy what is missing into the key file from a kit that holds it and run `squirrel verify %s` again; %s\n",
		rep.LackingKey, rep.Destination, status.KeyNames(rep.LackedKeys), rep.Destination, status.NoKitHoldsIt)
}

func printRetiredChecksums(errOut io.Writer, rep sync.RemoteVerifyReport) {
	if rep.Retired == 0 {
		return
	}
	fmt.Fprintf(errOut, "warning: %d object(s) or pack(s) on %q carry a %s checksum, which squirrel no longer computes. Nothing is known to be damaged, but nothing can show damage either, so their verified mark is withdrawn and offload keeps their files. \"A checksum squirrel no longer computes\" in the upgrade guide says how to prove them again.\n",
		rep.Retired, rep.Destination, strings.Join(rep.RetiredAlgos, " or "))
}

// printMirrorFailures writes one stderr line per mirror copy the pass found
// gone or changed; the next push writes each one again that the index still
// holds.
func printMirrorFailures(errOut io.Writer, rep sync.RemoteVerifyReport) {
	forEachLostCopy(rep.PathsMissing, rep.PathsEarlier, func(name string) {
		fmt.Fprintf(errOut, "error: copy %s on %q: recorded as stored but absent\n", name, rep.Destination)
	}, func(versions, verb string) {
		fmt.Fprintf(errOut, "error: %s on %q %s lost\n", versions, rep.Destination, verb)
	})
	for _, name := range rep.PathsChanged {
		fmt.Fprintf(errOut, "error: copy %s on %q: its size, mtime or BLAKE3 no longer matches what squirrel stored — possible corruption or tampering\n", name, rep.Destination)
	}
}

// forEachLostCopy calls current once for each name among names that stands for
// more than the earlier versions counted in earlier, and then versions once for
// those of each path.
func forEachLostCopy(names []string, earlier map[string]int, current func(name string), versions func(label, verb string)) {
	left := maps.Clone(earlier)
	var copies []string
	for _, name := range names {
		if left[name] > 0 {
			left[name]--
		} else {
			copies = append(copies, name)
		}
	}
	slices.Sort(copies)
	for _, name := range slices.Compact(copies) {
		current(name)
	}
	for _, name := range slices.Sorted(maps.Keys(earlier)) {
		if n := earlier[name]; n == 1 {
			versions("an earlier version of "+name, "is")
		} else {
			versions(fmt.Sprintf("%d earlier versions of %s", n, name), "are")
		}
	}
}

// printVerifyFailures writes one stderr line per missing or mismatched
// artifact (an object or a pack), naming the kind so a mixed destination's
// failures stay distinguishable.
func printVerifyFailures(errOut io.Writer, kind string, rep sync.RemoteVerifyReport, missing []string, mismatched []sync.RemoteObjectMismatch) {
	dest := rep.Destination
	for _, hash := range missing {
		fmt.Fprintf(errOut, "error: %s %s on %q: recorded as uploaded but absent from the remote\n", kind, artifactLabel(rep, hash), dest)
	}
	for _, m := range mismatched {
		if m.Algo == "" {
			fmt.Fprintf(errOut, "error: %s %s on %q: recorded as lost, and this pass could not confirm that it is back\n", kind, artifactLabel(rep, m.Hash), dest)
			continue
		}
		if m.Actual == "" {
			fmt.Fprintf(errOut, "error: %s %s on %q: recorded %s %s, but the remote no longer exposes a %s checksum\n",
				kind, artifactLabel(rep, m.Hash), dest, m.Algo, m.Recorded, m.Algo)
			continue
		}
		fmt.Fprintf(errOut, "error: %s %s on %q: recorded %s %s, remote now reports %s — possible corruption or tampering\n",
			kind, artifactLabel(rep, m.Hash), dest, m.Algo, m.Recorded, m.Actual)
	}
}

// artifactLabel names an object or pack by its hash, and by its file under the
// destination root where the two differ.
func artifactLabel(rep sync.RemoteVerifyReport, hash string) string {
	if name, ok := rep.StoredAs[hash]; ok {
		return fmt.Sprintf("%s (%s under the root)", hash, name)
	}
	return hash
}

// printStillLost writes one line per lost object or pack whose alarm an operator
// cleared.
func printStillLost(out io.Writer, kind string, rep sync.RemoteVerifyReport, hashes []string) {
	for _, hash := range hashes {
		fmt.Fprintf(out, "verify %s: %s %s: still lost, and its alarm was cleared earlier\n", rep.Destination, kind, artifactLabel(rep, hash))
	}
}
