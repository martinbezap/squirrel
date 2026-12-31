package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
)

// newStatusCmd returns the `squirrel status [volume]` cobra command: a
// read-only "am I safe?" grid answering, per (volume × target), whether
// every configured target is caught up and whether the volume's files are
// durable where its offload policy needs them (friction-log F16,
// F17, F23). It mutates nothing. The process exit code reflects the worst
// state — 0 green, 1 amber, 2 red — so the same command scripts a health
// check without parsing the grid.
func newStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status [volume]",
		Short: "Show per-target sync coverage and durability, and the offload-ready total",
		Args:  cobra.MaximumNArgs(1),
		// The amber/red signal is carried out as an exitCodeError; silence
		// cobra's own error printing so the grid is the only output and the
		// signal shows up purely in the exit status.
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var volume string
			if len(args) == 1 {
				volume = args[0]
			}
			err := runStatus(cmd, volume)
			// SilenceErrors keeps the scriptable green/amber/red exit-code
			// signal (an exitCodeError) from leaking a cobra "Error:" line. But
			// it also silences genuine failures — an unknown volume, a missing
			// config, a store error — which must still reach the user, so print
			// those here. The exit-code signal stays silent.
			var ec exitCodeError
			if err != nil && !errors.As(err, &ec) {
				fmt.Fprintln(cmd.ErrOrStderr(), cmd.ErrPrefix(), err.Error())
			}
			return err
		},
	}
	return cmd
}

func runStatus(cmd *cobra.Command, volume string) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		printLatchOfUnloadedConfig(cmd)
		return err
	}
	if volume != "" {
		if _, ok := cfg.Volumes[volume]; !ok {
			return fmt.Errorf("unknown volume %q (declare it in %s)", volume, cfg.Path)
		}
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	rep, err := status.Build(cmd.Context(), s, cfg)
	if err != nil {
		return err
	}
	worst := renderStatus(cmd.OutOrStdout(), rep, volume)
	if code := worst.ExitCode(); code != 0 {
		return exitCodeError{code: code}
	}
	return nil
}

// printLatchOfUnloadedConfig prints what the agent latched about the config
// file that did not load, which only the agent knows: which settings wait for a
// restart. The index is the one --db names, else the default one, and the latch
// counts only where it names this file. The path in the file itself is out of
// reach: without --db, a line asks for it where the default index can't be read
// or has latched another file. An index with nothing latched prints nothing.
func printLatchOfUnloadedConfig(cmd *cobra.Command) {
	configPath, err := cmd.Flags().GetString("config")
	if err != nil {
		return
	}
	configFile, err := os.Stat(configPath)
	if err != nil {
		return
	}
	dbPath, err := resolveDBPath(cmd, nil)
	if err != nil {
		return
	}
	drift, err := store.ReadConfigDrift(cmd.Context(), dbPath)
	latchedFile, _ := os.Stat(drift.Path)
	switch {
	case err == nil && os.SameFile(configFile, latchedFile):
		fmt.Fprintln(cmd.OutOrStdout(), status.ConfigDriftLabel(status.ConfigDriftAt(drift, time.Now())))
	case !store.IsNotFound(err) && !cmd.Flags().Changed("db"):
		fmt.Fprintln(cmd.OutOrStdout(), "to see which settings wait for a restart of the agent, name its index with --db")
	}
}

// renderStatus prints the grid and returns the worst level across the
// volumes it printed. When volume is non-empty only that volume is shown,
// and only its level drives the return (so a scripted per-volume check
// isn't reddened by an unrelated volume) — with one deliberate exception:
// what concerns the whole node — config drift, the key file, and untargeted
// alarms — counts on every scope.
func renderStatus(w io.Writer, rep status.Report, volume string) status.Level {
	worst := rep.NodeLevel()
	renderStatusNode(w, rep)
	for _, v := range rep.Volumes {
		if volume != "" && v.Name != volume {
			continue
		}
		renderStatusVolume(w, v)
		if v.Level() > worst {
			worst = v.Level()
		}
	}
	fmt.Fprintf(w, "overall: %s\n", status.TrafficLight(worst))
	return worst
}

// renderStatusNode prints the node-wide lines that head the output.
func renderStatusNode(w io.Writer, rep status.Report) {
	for _, a := range rep.UntargetedAlarms {
		fmt.Fprintln(w, status.UntargetedAlarmLabel(a, rep.Now))
	}
	if rep.ConfigDrift != nil {
		fmt.Fprintf(w, "%s\n", status.ConfigDriftLabel(*rep.ConfigDrift))
	}
	for _, warning := range rep.Keys.Warnings {
		fmt.Fprintln(w, warning)
	}
	if rep.Keys.Reminder != "" {
		fmt.Fprintln(w, rep.Keys.Reminder)
	}
}

// renderStatusVolume prints one volume's header, its target grid, its fleet
// block, and its offload-readiness line, reusing the shared status labels
// so the wording matches the TUI exactly.
func renderStatusVolume(w io.Writer, v status.VolumeStatus) {
	fmt.Fprintf(w, "\n%s  %s  [%s]\n", v.Name, v.Path, status.TrafficLight(v.Level()))
	fmt.Fprintf(w, "  index: %s\n", status.IndexLabel(v))
	if line := status.UnfinishedRestoreLabel(v); line != "" {
		fmt.Fprintf(w, "  %s\n", line)
	}
	renderStatusTargets(w, v.Targets)
	for _, t := range v.Targets {
		if line := status.InterruptedLabel(v.Name, t); line != "" {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	for _, f := range v.VerifyFailures {
		fmt.Fprintf(w, "  %s\n", status.VerifyFailureLabel(f))
	}
	renderStatusFleet(w, v.Fleet)
	for _, line := range status.WaitingLabels(v) {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if line := status.ChangedLabel(v); line != "" {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if line := status.OldVersionsLabel(v); line != "" {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if line := status.UnheldLabel(v); line != "" {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if line := status.AcceptedLabel(v); line != "" {
		fmt.Fprintf(w, "  %s\n", line)
	}
	fmt.Fprintf(w, "  %s\n", status.OffloadLabel(v.Offload))
}

// renderStatusTargets prints the per-(volume × target) coverage and
// durability grid: is each configured target caught up, and are the volume's
// files durable there.
func renderStatusTargets(w io.Writer, targets []status.TargetStatus) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  TARGET\tROLE\tLAST SYNC\tSTATE\tDURABLE\tMETHOD\tEVIDENCE")
	for _, t := range targets {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			t.Name, status.RoleLabel(t), status.LastSyncLabel(t), status.StateLabel(t),
			status.DurableLabel(t), status.MethodLabel(t), status.EvidenceLabel(t))
	}
	_ = tw.Flush()
	for _, t := range targets {
		if line := status.NeverPushedLabel(t); line != "" {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
}

// renderStatusFleet prints the fleet block: where else the volume lives and
// how current each of those copies is (#187). Absent for a volume with no
// other place — a never-indexed volume lives nowhere yet, and an empty
// table would be noise on a single-machine install.
func renderStatusFleet(w io.Writer, places []status.FleetPlace) {
	if len(places) == 0 {
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  FLEET\tKIND\tSTATE\tMISSING\tLAST CHANGE\tLAST VERIFIED\tAS OF")
	for _, p := range places {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			p.Name, p.Kind, status.FleetStateLabel(p), status.FleetMissingLabel(p),
			status.FleetChangeLabel(p), status.FleetVerifiedLabel(p), status.FleetAsOfLabel(p))
	}
	_ = tw.Flush()
}
