package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/volmark"
)

// wholeComputerOptions is what `restore --whole-computer` was given.
type wholeComputerOptions struct {
	From     string
	Snapshot string
	Execute  bool
	AssumeOK bool
	Force    bool
}

// wholeComputerPlan is what discovery found and what it implies — assembled
// before anything is touched, so the operator reads the whole sequence
// before agreeing to its first step.
type wholeComputerPlan struct {
	dest      *config.Destination
	volumes   []string
	snapshots []sync.IndexSnapshot
	chosen    sync.IndexSnapshot
	peers     []string
}

// runWholeComputerRestore drives the three phases in the order the runbook proves is the
// only safe one: index first, then bytes, then peers. The ordering is not a
// preference — restoring volumes before the catalog means restoring with
// nothing to verify against, and re-pairing peers before the index is back
// means a peer syncing into an empty node.
func runWholeComputerRestore(cmd *cobra.Command, opts wholeComputerOptions) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	if _, err := resolveDBPath(cmd, cfg); err != nil {
		return err
	}
	if opts.From == "" {
		return fmt.Errorf("--from is required: name the destination that holds this machine's index snapshots (one of %s)",
			strings.Join(destinationNames(cfg), ", "))
	}
	plan, err := planWholeComputerRestore(cmd, cfg, opts)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	printWholeComputerPlan(out, cfg, plan, opts)
	if !opts.Execute {
		fmt.Fprintf(out, "\nNothing has been touched. Re-run with --execute to begin, "+
			"confirming each phase as it comes.\n")
		return nil
	}
	cmd.SetIn(bufio.NewReader(cmd.InOrStdin()))
	return executeWholeComputerRestore(cmd, cfg, plan, opts)
}

// planWholeComputerRestore answers "what can be restored, and from where" without
// touching anything. It is the phase the issue asks for first and the one
// an operator may legitimately run alone, repeatedly, while deciding.
func planWholeComputerRestore(cmd *cobra.Command, cfg *config.Config, opts wholeComputerOptions) (wholeComputerPlan, error) {
	dest, ok := cfg.Destinations[opts.From]
	if !ok {
		if _, isNode := cfg.Nodes[opts.From]; isNode {
			return wholeComputerPlan{}, fmt.Errorf("%q is a machine, not a destination: `restore --whole-computer` installs an index from a destination. "+
				"To bring a folder's files back from it, run `squirrel restore <folder> --from %s --in-place` — see the disaster runbooks", opts.From, opts.From)
		}
		return wholeComputerPlan{}, fmt.Errorf("unknown destination %q (declared: %s)",
			opts.From, strings.Join(destinationNames(cfg), ", "))
	}
	plan := wholeComputerPlan{dest: dest, volumes: volumesSyncingTo(cfg, opts.From), peers: nodeNames(cfg)}
	if len(plan.volumes) == 0 {
		return wholeComputerPlan{}, fmt.Errorf("no volume in %s declares sync_to = [… %q …], so this destination holds nothing for this machine",
			cfg.Path, opts.From)
	}

	var err error
	plan.snapshots, err = sync.DiscoverIndexSnapshots(cmd.Context(), dest, plan.volumes)
	if err != nil {
		return wholeComputerPlan{}, err
	}
	plan.chosen, err = chooseSnapshot(plan.snapshots, opts.Snapshot, dest.Name)
	if err != nil {
		return wholeComputerPlan{}, err
	}
	return plan, nil
}

// chooseSnapshot picks the snapshot to install: the operator's if they
// named one, otherwise the newest. An empty listing is a hard stop with the
// reason spelled out, because "no snapshots" after a lost computer is the one
// answer an operator must not have to infer from a blank section.
func chooseSnapshot(snaps []sync.IndexSnapshot, want, destName string) (sync.IndexSnapshot, error) {
	if len(snaps) == 0 {
		return sync.IndexSnapshot{}, fmt.Errorf("no index snapshots found under %s — this destination carries bytes but no catalog, "+
			"so the volumes can still be restored by hand with `squirrel restore` once an index exists, "+
			"but there is nothing here to restore the index from. On an encrypted destination a wrong key file looks the same", destName)
	}
	if want == "" {
		return snaps[0], nil
	}
	for _, s := range snaps {
		if s.Name == want {
			return s, nil
		}
	}
	return sync.IndexSnapshot{}, fmt.Errorf("snapshot %q not found on %s; run without --snapshot to list what is there", want, destName)
}

// printWholeComputerPlan states what was found and what each phase will do
// before any of it happens.
func printWholeComputerPlan(out io.Writer, cfg *config.Config, plan wholeComputerPlan, opts wholeComputerOptions) {
	now := time.Now()
	fmt.Fprintf(out, "whole-computer restore from destination %s (%s)\n\n", plan.dest.Name, plan.dest.Type)

	fmt.Fprintf(out, "index snapshots found (%d):\n", len(plan.snapshots))
	for _, s := range plan.snapshots {
		marker := "  "
		if s.Name == plan.chosen.Name && s.Volume == plan.chosen.Volume {
			marker = "> "
		}
		fmt.Fprintf(out, "%s%s  %s  %s\n", marker, s.Volume, s.Name, snapshotAge(s, now))
	}

	fmt.Fprintf(out, "\nphase 1 — install the index\n")
	fmt.Fprintf(out, "  fetch %s (%s) and make it the live index.\n", plan.chosen.Name, snapshotAge(plan.chosen, now))
	fmt.Fprintf(out, "  any existing index is preserved beside it, not deleted.\n")
	fmt.Fprintf(out, "  refuses when the new index would forget offloaded files, and asks before it replaces one that is on disk.\n")

	fmt.Fprintf(out, "\nphase 2 — restore the volumes (%d)\n", len(plan.volumes))
	for _, v := range plan.volumes {
		fmt.Fprintf(out, "  %s ← %s, into %s\n", v, plan.dest.Name, cfg.Volumes[v].Path)
	}
	fmt.Fprintf(out, "  a missing folder is created and an empty one is claimed.\n")
	fmt.Fprintf(out, "  each is a `squirrel restore --in-place`, verified against the index from phase 1.\n")
	fmt.Fprintf(out, "  in a folder that already holds this volume's files, files that differ are replaced "+
		"and the replaced ones are kept under %s/.\n", sync.RestoreHistoryDirName)

	printLeftOutVolumes(out, cfg, plan)

	if len(plan.peers) > 0 {
		fmt.Fprintf(out, "\nphase 3 — re-pair the peers (%d)\n", len(plan.peers))
		for _, p := range plan.peers {
			fmt.Fprintf(out, "  %s\n", p)
		}
		fmt.Fprintf(out, "  squirrel prints the commands; pairing needs both machines, so it does not run them.\n")
	}
	printProofToRenew(out, cfg)
	if opts.Snapshot == "" && len(plan.snapshots) > 1 {
		fmt.Fprintf(out, "\n(--snapshot <name> installs a different one; the newest is the default.)\n")
	}
}

// firstSchemaWithNativeMirrors is the first index version of a squirrel that
// writes mirrors itself. It refuses what an older one wrote until a reset.
const firstSchemaWithNativeMirrors = 33

// printAfterInstall says how to go on once an index written at version written
// is installed.
func printAfterInstall(out io.Writer, cfg *config.Config, written int) {
	if written < firstSchemaWithNativeMirrors {
		fmt.Fprint(out, "\noffload frees nothing until every destination is copied to again. An older squirrel wrote this index: "+
			"instead of `squirrel verify` and `squirrel sync`, go on with the upgrading guide, from its step that resets each destination.\n")
		return
	}
	printProofToRenew(out, cfg)
}

// printProofToRenew says that offload waits for the installed index's proof to
// be renewed, and names each target of cfg, which may be nil, that the volumes
// push to and whose proof can free a file, with what renews it.
func printProofToRenew(out io.Writer, cfg *config.Config) {
	fmt.Fprint(out, "\noffload frees nothing until `squirrel verify` and `squirrel sync` renew the proof the installed index holds.\n")
	if cfg == nil {
		return
	}
	machines := machineRenewals(cfg)
	destinations, mirrored := destinationRenewals(cfg)
	if len(machines)+len(destinations) == 0 {
		return
	}
	fmt.Fprintf(out, "Once every volume is restored, renew each:\n%s", strings.Join(append(machines, destinations...), ""))
	if len(machines) > 0 {
		fmt.Fprintln(out, "For a machine, keep that order: without the restore and the index first, the sync can replace newer versions there with older ones. The restore also replaces edits which no sync has carried yet, and keeps them under "+sync.RestoreHistoryDirName+"/.")
	}
	if mirrored {
		fmt.Fprintln(out, "If `verify` finds something, run it again after the sync.")
	}
}

// machineRenewals has a line for each machine the volumes push to. What the
// machine holds newer than the installed index comes back before the sync.
func machineRenewals(cfg *config.Config) []string {
	var lines []string
	for _, name := range sortedKeys(cfg.Nodes) {
		var first []string
		for _, v := range volumesSyncingTo(cfg, name) {
			first = append(first, fmt.Sprintf("`squirrel restore %s --from %s --in-place`, `squirrel index %s`", v, name, v))
		}
		if len(first) > 0 {
			lines = append(lines, fmt.Sprintf("  %s: %s, then `squirrel sync --to %s`\n", name, strings.Join(first, ", "), name))
		}
	}
	return lines
}

// destinationRenewals has a line for each destination the volumes push to
// whose proof can free a file, and reports whether one of them is a mirror.
func destinationRenewals(cfg *config.Config) (lines []string, mirrored bool) {
	for _, name := range sortedKeys(cfg.Destinations) {
		dest := cfg.Destinations[name]
		if len(volumesSyncingTo(cfg, name)) == 0 {
			continue
		}
		var needs string
		if dest.Type == "sftp" && dest.Format == config.FormatEncrypted {
			needs = " (only with a hash command on its server)"
		}
		mirrored = mirrored || dest.Format == config.FormatMirror
		lines = append(lines, fmt.Sprintf("  %s: `squirrel verify %s`, then `squirrel sync --to %s`%s\n", name, name, name, needs))
	}
	return lines, mirrored
}

// printLeftOutVolumes names each configured volume the restore leaves alone
// and whose folder is not on this machine yet, with the command that brings it
// back.
func printLeftOutVolumes(out io.Writer, cfg *config.Config, plan wholeComputerPlan) {
	var lines []string
	for _, name := range sortedKeys(cfg.Volumes) {
		vol := cfg.Volumes[name]
		_, unclaimed := volmark.Read(vol.Path)
		if unclaimed != nil && !slices.Contains(plan.volumes, name) {
			lines = append(lines, fmt.Sprintf("  %s: %s\n", name, howToRestore(cfg, vol)))
		}
	}
	if len(lines) > 0 {
		fmt.Fprintf(out, "\nnot restored, because they don't sync to %s.\n"+
			"Run these right after this restore, before you index, sync or offload anything. Each `restore --whole-computer` replaces the index:\n%s",
			plan.dest.Name, strings.Join(lines, ""))
	}
}

// howToRestore names the command for a volume the installed index was not
// taken from. Only the index a destination's own pushes uploaded is as new as
// what that destination holds; a machine lists what it holds itself.
func howToRestore(cfg *config.Config, vol *config.Volume) string {
	for _, target := range vol.SyncTo {
		if _, ok := cfg.Destinations[target]; ok {
			return fmt.Sprintf("run `squirrel restore --whole-computer --from %s --execute`", target)
		}
	}
	for _, target := range vol.SyncTo {
		if _, ok := cfg.Nodes[target]; ok {
			return fmt.Sprintf("run `squirrel restore %s --from %s --in-place`", vol.Name, target)
		}
	}
	return "it syncs nowhere"
}

// snapshotAge renders a snapshot's age, or says plainly that the filename
// does not carry one rather than implying freshness it cannot vouch for.
func snapshotAge(s sync.IndexSnapshot, now time.Time) string {
	age, ok := s.Age(now)
	if !ok {
		return "(age unknown — filename not in the expected form)"
	}
	return status.HumanAge(age) + " old"
}

// executeWholeComputerRestore runs the phases, each behind its own confirmation, and
// stops after a phase that was refused or failed.
// A declined phase ends the run: each phase reports whether it went ahead,
// and a false stops the sequence where it stands. Continuing past a "no"
// would restore volumes against an index that was never installed, and
// would claim "restore complete" over work the operator declined — the
// half-restore this mode exists to prevent. Declining is not an error, so
// the command still exits 0; a question left without an answer ends it with one.
func executeWholeComputerRestore(cmd *cobra.Command, cfg *config.Config, plan wholeComputerPlan, opts wholeComputerOptions) error {
	out := cmd.OutOrStdout()
	written, proceeded, err := installIndexPhase(cmd, cfg, plan, opts)
	if err != nil || !proceeded {
		return err
	}
	defer printAfterInstall(out, cfg, written)
	proceeded, err = restoreVolumesPhase(cmd, cfg, plan, opts)
	if err != nil || !proceeded {
		return err
	}
	printRepairGuidance(out, cfg, plan)
	printCompletion(cmd, plan)
	printLeftOutVolumes(out, cfg, plan)
	return nil
}

// printCompletion closes a whole-computer restore, and names what stays closed when the
// key file is older than the destination's newest index snapshot.
func printCompletion(cmd *cobra.Command, plan wholeComputerPlan) {
	out := cmd.OutOrStdout()
	newest := plan.snapshots[0]
	opens, err := sync.KeyFileOpensSnapshot(cmd.Context(), plan.dest, newest)
	switch {
	case err != nil:
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not check that the key file opens the newest index snapshot: %v\n", err)
	case !opens:
		fmt.Fprintf(out, "\nrestore complete as far as the key file reaches: no key in %s opens the newest index snapshot, %s. "+
			"Files written with a newer key stay closed, and files added after the installed snapshot are missing from the index. "+
			"Before you sync, copy the newer key into the key file from a kit that holds it and run the same command again.\n",
			plan.dest.KeyFile, newest.Name)
		return
	}
	fmt.Fprintf(out, "\nrestore complete. `squirrel status` now answers for this machine again.\n")
}

// installIndexPhase fetches the chosen snapshot and installs it as the live
// index. It returns the index version the snapshot was written at.
func installIndexPhase(cmd *cobra.Command, cfg *config.Config, plan wholeComputerPlan, opts wholeComputerOptions) (int, bool, error) {
	ok, err := confirmPhase(cmd, opts, fmt.Sprintf(
		"phase 1: fetch %s and make it this machine's index?", plan.chosen.Name), "nothing has changed")
	if !ok {
		return 0, false, err
	}

	dbPath, err := resolveDBPath(cmd, cfg)
	if err != nil {
		return 0, false, err
	}
	lock, err := lockLiveIndex(cmd, cfg)
	if err != nil {
		return 0, false, fmt.Errorf("install restored index: %w", err)
	}
	defer func() { _ = lock.Close() }()
	// Fetched beside the live index, on the disk that has to hold it.
	dir, err := os.MkdirTemp(filepath.Dir(dbPath), "squirrel-restore-")
	if err != nil {
		return 0, false, fmt.Errorf("create staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	staged := filepath.Join(dir, plan.chosen.Name)

	written, err := fetchIndexCopy(cmd, plan, staged)
	if err != nil {
		return 0, false, err
	}
	proceed, err := guardFreedFiles(cmd, cfg, plan, opts, dbPath, staged)
	if err != nil {
		return 0, false, fmt.Errorf("install restored index: %w", err)
	}
	if !proceed {
		return 0, false, nil
	}
	// runDBRestore preflights the schema version, withdraws the snapshot's
	// proof, records the restore in the index it installs and preserves the
	// outgoing one.
	// Calling it rather than reimplementing is the point of the verb: the guided
	// flow sequences the mechanisms, it does not fork them.
	if _, err := runDBRestore(cmd, cfg, staged, indexSourceNote(plan), nil); err != nil {
		return 0, false, fmt.Errorf("install restored index: %w", err)
	}
	return written, true, nil
}

// fetchIndexCopy writes the chosen snapshot to path, brought up to date, and
// returns the index version it was written at.
func fetchIndexCopy(cmd *cobra.Command, plan wholeComputerPlan, path string) (int, error) {
	fmt.Fprintf(cmd.OutOrStdout(), "fetching %s …\n", plan.chosen.Name)
	if err := sync.FetchIndexSnapshot(cmd.Context(), plan.dest, plan.chosen, path); err != nil {
		return 0, err
	}
	written, err := store.PreflightCheckSnapshot(cmd.Context(), path)
	if err == nil {
		err = store.UpgradeIndexCopy(path)
	}
	if err != nil {
		return 0, fmt.Errorf("install restored index: %w", err)
	}
	return written, nil
}

// indexSourceNote names the snapshot a whole-computer restore installs, where it came from and
// when it was taken: "unknown" when its name carries no time.
func indexSourceNote(plan wholeComputerPlan) string {
	takenAt := "unknown"
	if !plan.chosen.TakenAt.IsZero() {
		takenAt = plan.chosen.TakenAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("snapshot=%s taken_at=%s volume=%s destination=%s",
		plan.chosen.Name, takenAt, plan.chosen.Volume, plan.dest.Name)
}

// restoreVolumesPhase restores each volume the destination carries, one
// confirmation for the phase rather than one per volume — the operator has
// already seen the list, and a per-volume prompt on a five-volume hub is
// ceremony, not consent.
func restoreVolumesPhase(cmd *cobra.Command, cfg *config.Config, plan wholeComputerPlan, opts wholeComputerOptions) (bool, error) {
	ok, err := confirmPhase(cmd, opts, fmt.Sprintf(
		"phase 2: restore %d volume(s) from %s into their configured paths?", len(plan.volumes), plan.dest.Name),
		"the index is installed and no folder is restored")
	if err != nil {
		return false, fmt.Errorf("%w. %s", err, notStartedRestoreWarning)
	}
	if !ok {
		fmt.Fprintf(cmd.OutOrStdout(), "The index is installed and no volume has been restored. "+
			"To restore them, run the same command again. %s.\n", notStartedRestoreWarning)
		return false, nil
	}
	if err := claimVolumeFolders(cmd, cfg, plan.volumes, plan.dest.Name); err != nil {
		return false, fmt.Errorf("%w — the restore stopped here; the index is installed and no volume has been restored. "+
			"Fix the cause, then run the same command again. %s", err, notStartedRestoreWarning)
	}
	// The config was read before the index was replaced; volumes are keyed
	// by name in both, so the list stays valid across the install.
	if err := restorePlannedVolumes(cmd, cfg, plan); err != nil {
		return false, err
	}
	return true, nil
}

// restorePlannedVolumes restores every volume it can and reports together the
// ones that failed and the ones the installed index doesn't know. A cancelled
// command stops it at once.
func restorePlannedVolumes(cmd *cobra.Command, cfg *config.Config, plan wholeComputerPlan) error {
	var failed []error
	var empty []string
	for _, name := range plan.volumes {
		fmt.Fprintf(cmd.OutOrStdout(), "\nrestoring %s …\n", name)
		rep, err := runRestore(cmd, name, plan.dest.Name, sync.RestoreOptions{InPlace: true})
		if cancelled := cmd.Context().Err(); cancelled != nil {
			return fmt.Errorf("restore %s: %w — the whole-computer restore stopped here; the index is installed. "+
				"Run the same command again. %s", name, cancelled, unfinishedRestoreWarning)
		}
		switch {
		case err != nil:
			failed = append(failed, fmt.Errorf("restore %s: %w", name, err))
		case rep.Transfer.Transferred+rep.Transfer.Checked == 0:
			empty = append(empty, name)
		}
	}
	unknown, err := unknownVolumes(cmd, cfg, plan, empty)
	if err != nil {
		return errors.Join(append(failed, err)...)
	}
	advice := ""
	if len(failed) > 0 {
		advice = " Fix the cause, then run the same command again. " + unfinishedRestoreWarning
	}
	if all := append(failed, unknown...); len(all) > 0 {
		return fmt.Errorf("%w\nevery other volume of the plan is restored; the index is installed.%s", errors.Join(all...), advice)
	}
	return nil
}

func claimVolumeFolders(cmd *cobra.Command, cfg *config.Config, names []string, from string) error {
	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	vols := make([]*config.Volume, len(names))
	for i, name := range names {
		vols[i] = cfg.Volumes[name]
	}
	return sync.ClaimRestoreFolders(cmd.Context(), s, vols, from)
}

// printRepairGuidance names the commands that re-establish each peer
// relationship. It prints rather than runs: pairing writes to both
// machines' configs and needs the peer reachable and consenting, which is
// not something a restore on this side can assume.
func printRepairGuidance(out io.Writer, cfg *config.Config, plan wholeComputerPlan) {
	if len(plan.peers) == 0 {
		return
	}
	fmt.Fprintf(out, "\nphase 3 — re-pair the peers\n")
	fmt.Fprintf(out, "  this machine's index and bytes are back; its peer trust material is not.\n")
	fmt.Fprintf(out, "  if this machine's TLS identity was lost with it, mint a new one first:\n")
	fmt.Fprintf(out, "      squirrel agent cert\n")
	fmt.Fprintf(out, "  then, for each peer, re-pair from whichever side is reachable:\n")
	for _, p := range plan.peers {
		node := cfg.Nodes[p]
		fmt.Fprintf(out, "      squirrel node pair %s    # %s\n", p, node.Endpoint)
	}
	fmt.Fprintf(out, "  `squirrel config check` then confirms every pairing before the first sync.\n")
}

// confirmPhase asks once and treats anything typed but an explicit yes as a
// stop. A missing answer is an error, which says what has changed so far. --yes
// answers for a rehearsed restore. The questions of a run share one buffered
// reader, so piped answers take turns.
func confirmPhase(cmd *cobra.Command, opts wholeComputerOptions, question, changed string) (bool, error) {
	out := cmd.OutOrStdout()
	if opts.AssumeOK {
		fmt.Fprintf(out, "\n%s yes (--yes)\n", question)
		return true, nil
	}
	fmt.Fprintf(out, "\n%s [y/N] ", question)
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(out)
		return false, fmt.Errorf("no answer read, so %s: run the same command again and answer, or pass --yes", changed)
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	fmt.Fprintf(out, "stopped. Nothing further has been changed.\n")
	return false, nil
}

// volumesSyncingTo returns the config's volumes that push to the named
// target, in name order — the volumes that destination can hold.
func volumesSyncingTo(cfg *config.Config, target string) []string {
	var out []string
	for _, name := range sortedKeys(cfg.Volumes) {
		if slices.Contains(cfg.Volumes[name].SyncTo, target) {
			out = append(out, name)
		}
	}
	return out
}

// destinationNames and nodeNames list the config's declared names for error
// messages and the re-pairing phase.
func destinationNames(cfg *config.Config) []string { return sortedKeys(cfg.Destinations) }
func nodeNames(cfg *config.Config) []string        { return sortedKeys(cfg.Nodes) }
