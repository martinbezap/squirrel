package main

import (
	"cmp"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/sync"
)

// newSyncCmd returns the `squirrel sync` cobra command. With no arguments
// it syncs every (volume, destination) pair declared in config. With one
// positional argument it syncs every destination for that volume; with
// --to it narrows to a single pair.
func newSyncCmd() *cobra.Command {
	var (
		to       string
		dryRun   bool
		initDst  bool
		progress bool
	)
	cmd := &cobra.Command{
		Use:   "sync [<volume>]",
		Short: "Push configured volumes to their destinations",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			volumeName := ""
			if len(args) == 1 {
				volumeName = args[0]
			}
			return runSync(cmd, volumeName, to, progress, sync.Options{
				DryRun: dryRun,
				Init:   initDst,
			})
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "limit to this destination name (default: every destination declared on the volume)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview what a push would transfer without transferring; no runs row is written")
	cmd.Flags().BoolVar(&initDst, "init", false, "authorise first-use destination bootstrap: write a .squirrel-volume marker (refused without --init so a typo or outage can't mint a fresh empty target)")
	cmd.Flags().BoolVarP(&progress, "progress", "P", false, "show live transfer progress (auto-enabled on a terminal; use --progress=false to force off)")
	return cmd
}

func runSync(cmd *cobra.Command, volumeName, destinationName string, progress bool, opts sync.Options) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	pairs, err := sync.PairsFor(cfg, volumeName, destinationName)
	if err != nil {
		return err
	}
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	out := cmd.OutOrStdout()
	// A dry run writes no run rows to snapshot against.
	if !opts.DryRun {
		opts.Snapshot = sync.NewSnapshotter(s, snapshotConfig(cfg, s.Path()))
	}

	// Progress renders to stderr (leaving stdout for the summary lines). A
	// fresh printer per pair so the rate/ETA reflect that one transfer; it
	// is cleared before its pair's report is printed on a clean line.
	showProgress := progressEnabled(cmd, progress)

	var anyFailed bool
	for _, p := range pairs {
		var pp *progressPrinter
		if showProgress {
			pp = newProgressPrinter(cmd.ErrOrStderr())
			opts.Progress = pp.update
		}
		rep, err := sync.RunPair(cmd.Context(), s, p, opts)
		if pp != nil {
			pp.clear()
		}
		printSyncReport(out, rep, err, false)
		if err != nil || rep.Status != "success" {
			anyFailed = true
		}
	}
	if anyFailed {
		return fmt.Errorf("one or more sync runs did not succeed")
	}
	return nil
}

// snapshotConfig resolves the [backups] config into the sync package's
// SnapshotConfig, filling an empty backups dir with the default sibling
// backups/ directory next to the live DB (the same tier `db backup` and
// the pre-migration snapshots use).
func snapshotConfig(cfg *config.Config, dbPath string) sync.SnapshotConfig {
	dir := cfg.Backups.Dir
	if dir == "" {
		dir = defaultBackupsDir(dbPath)
	}
	return sync.SnapshotConfig{
		Dir:       dir,
		Keep:      cfg.Backups.Keep,
		CloudKeep: cfg.Backups.CloudKeep,
	}
}

// printSyncReport renders one pair's outcome. reverse flips the arrow to
// destination → volume for restores, whose bytes flow the other way from
// a sync (the restore-arrow friction item).
func printSyncReport(w io.Writer, rep sync.Report, runErr error, reverse bool) {
	r := rep.Transfer
	for _, msg := range rep.Warnings {
		fmt.Fprintf(w, "warning: %s\n", msg)
	}
	for _, msg := range rep.NodePendingWarnings {
		fmt.Fprintf(w, "warning: peer reports %s\n", msg)
	}
	src, dst := rep.Volume, rep.Destination
	if reverse {
		src, dst = rep.Destination, rep.Volume
	}
	// A run that never reached a terminal state — a preflight error before
	// its runs row was allocated (unindexed volume, "already running") —
	// carries an empty status and run=0; the counter line would read
	// "status= … run=0", pure noise. Skip it and let the error below carry
	// the message. Gates that mint a 'refused' row (#157) do have a status
	// and run id, so they still print as their own condition (friction
	// F11d).
	if rep.Status != "" {
		printSyncSummaryLine(w, rep, src, dst)
	}
	if rep.NodeReceiverRunID != 0 {
		fmt.Fprintf(w, "  receiver_run=%d matched=%d mismatched=%d missing=%d conflicts=%d\n",
			rep.NodeReceiverRunID,
			len(rep.NodeVerify.Matched),
			len(rep.NodeVerify.Mismatched),
			len(rep.NodeVerify.Missing),
			len(rep.NodeConflicts),
		)
		for _, m := range rep.NodeVerify.Mismatched {
			fmt.Fprintf(w, "    mismatched %s: expected %s, actual %s\n", m.Path, m.ExpectedHex, m.ActualHex)
		}
		if rep.DurabilityPull.Fetched > 0 {
			fmt.Fprintf(w, "  durability: applied %d/%d peer entries\n",
				rep.DurabilityPull.Applied, rep.DurabilityPull.Fetched)
		}
	}
	printFetch(w, rep)
	for _, p := range rep.NodeBehind {
		fmt.Fprintf(w, "  behind %[1]s: %[2]s had this version before and kept what it has there now — look at both; to take %[2]s's, move yours out of the folder, copy it here, run `squirrel index %[3]s` and sync again\n", p, rep.Destination, rep.Volume)
	}
	for _, c := range rep.NodeConflicts {
		fmt.Fprintf(w, "  conflict %s: %s — was %s, now %s\n",
			c.Path, c.Reason, c.ReceiverBlake3Hex, c.InitiatorBlake3Hex)
		if c.PreservedAtPath != "" {
			fmt.Fprintf(w, "    preserved at %s:%s\n", rep.Destination, c.PreservedAtPath)
		}
	}
	for _, c := range rep.NodeContested {
		fmt.Fprintf(w, "  contested %s: frozen by a prior conflict — bytes refused, not delivered\n", c.Path)
		if c.PreservedAtPath != "" {
			fmt.Fprintf(w, "    versions live %s, preserved %s at %s:%s\n",
				c.LiveBlake3Hex, c.PreservedBlake3Hex, rep.Destination, c.PreservedAtPath)
		}
		// Quote the args: a contested path may contain whitespace
		// (validateRelPath allows it), which would otherwise split into
		// several shell words when the operator copy-pastes the hint.
		fmt.Fprintf(w, "    resolve on %s with: squirrel conflicts resolve %q %q, then sync again here\n", rep.Destination, rep.Volume, c.Path)
	}
	for _, ff := range r.FailedFiles {
		// Some errors belong to the whole transfer and have no Object.
		// Render those as a bare "error: ..." rather than "error : ...".
		if ff.Object == "" {
			fmt.Fprintf(w, "  error: %s\n", ff.Message)
		} else {
			fmt.Fprintf(w, "  error %s: %s\n", ff.Object, ff.Message)
		}
	}
	if rep.FinishErr != nil {
		// Distinct from transfer errors: the data is at the destination, but
		// the runs row is stuck in 'running' until manually reconciled.
		fmt.Fprintf(w, "  warning: failed to record terminal run state: %v\n", rep.FinishErr)
	}
	if rep.SnapshotErr != nil {
		// Defense-in-depth only: the sync itself succeeded; the index
		// snapshot or its ride-along did not. Surface it without colouring
		// the run's status.
		fmt.Fprintf(w, "  warning: index snapshot: %v\n", rep.SnapshotErr)
	}
	if runErr != nil {
		fmt.Fprintf(w, "  %v\n", runErr)
	}
}

// maxFetchLines is how many files of each kind the report of a fetch names.
const maxFetchLines = 100

// printFetch renders what a sync with a machine brought from there, if there is
// anything to say.
func printFetch(w io.Writer, rep sync.Report) {
	f := rep.Fetch
	if f.Stopped != "" {
		fmt.Fprintf(w, "  fetch stopped: %s; the next sync goes on\n", f.Stopped)
	}
	if len(f.Taken)+len(f.Left)+len(f.Failed) == 0 {
		return
	}
	fmt.Fprintf(w, "  fetched=%d bytes=%d left=%d failed=%d\n", len(f.Taken), f.Bytes, len(f.Left), len(f.Failed))
	if f.DryRun {
		for _, p := range f.Taken[:min(len(f.Taken), maxFetchLines)] {
			fmt.Fprintf(w, "    would fetch %s\n", p)
		}
	}
	if f.Unlisted != "" {
		fmt.Fprintf(w, "    not listed yet: %s — run `squirrel index %s` before you delete or rename a fetched file, or it comes back\n", f.Unlisted, rep.Volume)
	}
	for _, left := range f.Left[:min(len(f.Left), maxFetchLines)] {
		fmt.Fprintf(w, "    left on %s %s: %s\n", rep.Destination, left.Object, left.Message)
	}
	for _, failed := range f.Failed[:min(len(f.Failed), maxFetchLines)] {
		fmt.Fprintf(w, "    not fetched %s: %s\n", cmp.Or(failed.Object, "from "+rep.Destination), failed.Message)
	}
}

// printSyncSummaryLine renders the one-line counter summary for a pair,
// keyed off the handler's verification method. src/dst carry the already
// direction-resolved endpoints. The default (mirror / peer / restore)
// line reports already_correct so an in-sync no-op is distinguishable from
// an empty one — transferred=0 alone is ambiguous (friction F7).
func printSyncSummaryLine(w io.Writer, rep sync.Report, src, dst string) {
	r := rep.Transfer
	switch rep.Format {
	case config.FormatEncrypted:
		// Packed pushes count objects, with skipped = hashes the
		// destination already recorded, entries = manifest segment lines,
		// and fingerprints = server checksums recorded for the fresh
		// uploads.
		fmt.Fprintf(w, "%s → %s  status=%s objects=%d skipped=%d errors=%d bytes=%d entries=%d fingerprints=%d run=%d\n",
			src, dst, rep.Status,
			r.Transferred, r.Checked, r.DisplayErrors(), r.Bytes,
			rep.Verification.Files, rep.Fingerprints, rep.RunID,
		)
		// A packed dry-run reports its pack-side routing here; the
		// object side rode the objects=/bytes= counters above. Only a
		// packed dry-run sets SizeBand, so this line is preview-only.
		if p := rep.PackPreview; p.SizeBand > 0 {
			fmt.Fprintf(w, "  would pack %d content(s) (%d uncompressed byte(s)) into ~%d pack(s), each targeting %d compressed byte(s)\n",
				p.Contents, p.Bytes, p.Packs, p.SizeBand)
		}
	default:
		fmt.Fprintf(w, "%s → %s  status=%s transferred=%d already_correct=%d errors=%d bytes=%d run=%d\n",
			src, dst, rep.Status,
			r.Transferred, rep.AlreadyCorrect, r.DisplayErrors(), r.Bytes, rep.RunID,
		)
	}
}
