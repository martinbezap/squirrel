package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/status"
)

// Per-check status markers. statusFail is fatal (the command exits
// non-zero); statusWarn is advisory (surfaced, but the config is usable);
// statusOK is a clean line.
const (
	statusOK   = "ok"
	statusWarn = "warn"
	statusFail = "FAIL"
)

// newConfigCheckCmd returns `squirrel config check`: parse + resolve the
// whole config (env vars included), stat volume paths,
// validate offload policies against target capabilities, and print an
// affirmative summary (F4). It is strictly read-only — it never creates a
// path, cert, or database — per the "CLI is for change and for questions"
// principle: this is a question.
func newConfigCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Parse and resolve the config, stat its paths, and report what it declares",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConfigCheck(cmd)
		},
	}
}

// checkTally accumulates fatal/advisory counts across the report sections.
type checkTally struct {
	fails int
	warns int
}

func (t *checkTally) add(status string) {
	switch status {
	case statusFail:
		t.fails++
	case statusWarn:
		t.warns++
	}
}

func runConfigCheck(cmd *cobra.Command) error {
	// requireConfig both loads and resolves: a parse error, an unknown
	// field, or an unset { env = "VAR" } secret surfaces here as the
	// check's failure, which is exactly the "did everything resolve?"
	// question this command answers.
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	if _, err := resolveDBPath(cmd, cfg); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "config: %s\n\n", cfg.Path)

	var tally checkTally
	checkVolumes(cfg, out, &tally)
	checkDestinations(cfg, out, &tally)
	checkNodes(cfg, out, &tally)
	checkKeyFile(cfg, out, &tally)
	checkOffloadPolicies(cfg, out, &tally)

	return printSummary(out, cfg, tally)
}

// printCheckLine renders one aligned status line: "  ok    name  detail".
func printCheckLine(out io.Writer, status, name, detail string) {
	if detail == "" {
		fmt.Fprintf(out, "  %-4s  %s\n", status, name)
		return
	}
	fmt.Fprintf(out, "  %-4s  %s  %s\n", status, name, detail)
}

func checkVolumes(cfg *config.Config, out io.Writer, tally *checkTally) {
	fmt.Fprintf(out, "volumes (%d)\n", len(cfg.Volumes))
	for _, name := range sortedKeys(cfg.Volumes) {
		vol := cfg.Volumes[name]
		status, detail := statVolumePath(vol.Path)
		tally.add(status)
		printCheckLine(out, status, name, joinDetail(vol.Path, detail))
	}
}

// checkDestinations lists the destinations. Each one resolved, and whether it
// is reachable is a sync-time concern, so the one warning is about its checks.
func checkDestinations(cfg *config.Config, out io.Writer, tally *checkTally) {
	fmt.Fprintf(out, "destinations (%d)\n", len(cfg.Destinations))
	cadences := cfg.VerifyCadences()
	for _, name := range sortedKeys(cfg.Destinations) {
		d := cfg.Destinations[name]
		status, detail := statusOK, d.Type+" "+d.Layout
		if warning := amberBeforeNextCheck(cfg, name, cadences[name]); warning != "" {
			status, detail = statusWarn, joinDetail(detail, warning)
		}
		tally.add(status)
		printCheckLine(out, status, name, detail)
	}
}

// amberBeforeNextCheck warns of a verify_warn_after shorter than every, the
// time between two checks of the destination. An agent runs that cadence, and
// `status` turns amber for freed files alone, so it takes both an [agent] block
// and a folder with offload_requires.
func amberBeforeNextCheck(cfg *config.Config, destination string, every time.Duration) string {
	warnAfter := cfg.VerifyWarnAfter(destination)
	if cfg.Agent == nil || !anyFolderOffloads(cfg) || warnAfter >= every {
		return ""
	}
	return fmt.Sprintf("verify_warn_after (%s) is shorter than the %s between two checks, "+
		"so status can turn amber before the next check is due; raise verify_warn_after or lower verify_every", warnAfter, every)
}

func anyFolderOffloads(cfg *config.Config) bool {
	for _, v := range cfg.Volumes {
		if len(v.OffloadRequires) > 0 {
			return true
		}
	}
	return false
}

func checkNodes(cfg *config.Config, out io.Writer, tally *checkTally) {
	fmt.Fprintf(out, "nodes (%d)\n", len(cfg.Nodes))
	cadences := cfg.VerifyCadences()
	for _, name := range sortedKeys(cfg.Nodes) {
		n := cfg.Nodes[name]
		// A node resolves to one endpoint and nothing else to stat: bytes
		// and plan both travel over it, so whether the peer answers is a
		// sync-time concern, exactly as a destination's reachability is.
		status, detail := statusOK, n.Endpoint.String()
		if warning := amberBeforeNextCheck(cfg, name, cadences[name]); warning != "" {
			status, detail = statusWarn, joinDetail(detail, warning)
		}
		tally.add(status)
		printCheckLine(out, status, name, detail)
	}
}

func checkKeyFile(cfg *config.Config, out io.Writer, tally *checkTally) {
	file := status.InspectKeyFile(keys.Path(cfg.Path))
	if file.NoKey() && len(status.EncryptedDestinations(cfg)) == 0 {
		return
	}
	state, line, detail := statusWarn, "", ""
	switch {
	case file.NoKey():
		line = file.NoKeyLine()
	case file.Trouble() != "":
		line = file.Trouble()
	case file.OthersCanRead:
		line = file.ReadableWarning()
	default:
		state, line, detail = statusOK, file.Path, plural(len(file.Fingerprints), "key")
	}
	fmt.Fprintln(out, "key file")
	tally.add(state)
	printCheckLine(out, state, line, detail)
}

func checkOffloadPolicies(cfg *config.Config, out io.Writer, tally *checkTally) {
	names := offloadVolumeNames(cfg)
	if len(names) == 0 {
		return
	}
	fmt.Fprintf(out, "offload policies (%d)\n", len(names))
	for _, name := range names {
		for _, target := range cfg.Volumes[name].OffloadRequires {
			status, detail := offloadTargetStatus(cfg, cfg.Volumes[name], target)
			tally.add(status)
			printCheckLine(out, status, name+" → "+target, detail)
		}
	}
}

// offloadTargetStatus classifies one offload_requires target of vol. A
// destination that can never yield offload-grade evidence (an sftp mirror, F21)
// is a fatal misconfiguration — the gate would wait forever. A name the config
// declares nowhere, or a target outside the volume's sync_to, gets a warning,
// since no sync of this machine reaches it.
func offloadTargetStatus(cfg *config.Config, vol *config.Volume, target string) (status, detail string) {
	d, isDestination := cfg.Destinations[target]
	if isDestination {
		if capable, reason := d.CanEverGateOffload(); !capable {
			return statusFail, "never yields offload evidence: " + reason
		}
	}
	if _, isNode := cfg.Nodes[target]; !isDestination && !isNode {
		return statusWarn, "this config declares no destination or node of that name, so offload frees nothing; " +
			"declare it, or take it out of offload_requires"
	}
	if !slices.Contains(vol.SyncTo, target) {
		return statusWarn, "this machine doesn't sync the volume there, so offload frees nothing new on it; " +
			"add it to sync_to or take it out of offload_requires"
	}
	if isDestination {
		return statusOK, "destination"
	}
	return statusOK, "peer node (peer-blake3 evidence)"
}

func printSummary(out io.Writer, cfg *config.Config, tally checkTally) error {
	fmt.Fprintln(out)
	counts := fmt.Sprintf("%d volumes, %d destinations, %d nodes",
		len(cfg.Volumes), len(cfg.Destinations), len(cfg.Nodes))
	switch {
	case tally.fails > 0:
		fmt.Fprintf(out, "%s — %s, %s\n", counts,
			plural(tally.fails, "problem"), plural(tally.warns, "warning"))
		return fmt.Errorf("config check found %d problem(s)", tally.fails)
	case tally.warns > 0:
		fmt.Fprintf(out, "%s — resolvable, %s\n", counts, plural(tally.warns, "warning"))
		return nil
	default:
		fmt.Fprintf(out, "%s — all resolvable\n", counts)
		return nil
	}
}

// statVolumePath stats a local volume root. A missing path or non-directory
// is fatal; an empty directory is advisory (F8: a typo'd or unmounted path
// looks identical to a genuinely new volume, so it must be flagged, not
// hard-failed).
func statVolumePath(path string) (status, detail string) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return statusFail, "does not exist"
	case err != nil:
		return statusFail, err.Error()
	case !info.IsDir():
		return statusFail, "not a directory"
	}
	empty, err := dirIsEmpty(path)
	if err != nil {
		return statusWarn, "unreadable: " + err.Error()
	}
	if empty {
		return statusWarn, "empty directory — new volume or wrong mount?"
	}
	return statusOK, ""
}

// dirIsEmpty reports whether dir contains no entries, reading just one name
// rather than the whole listing.
func dirIsEmpty(dir string) (bool, error) {
	f, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	_, err = f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return false, err
}

// offloadVolumeNames returns the sorted names of volumes that declare an
// offload policy.
func offloadVolumeNames(cfg *config.Config) []string {
	var names []string
	for name, vol := range cfg.Volumes {
		if len(vol.OffloadRequires) > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// joinDetail appends a parenthetical/extra detail to a base string when the
// detail is non-empty.
func joinDetail(base, detail string) string {
	if detail == "" {
		return base
	}
	return base + "  " + detail
}

// plural renders "N thing" / "N things" for a count.
func plural(n int, thing string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, thing)
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// sortedKeys returns the map keys sorted, for stable report ordering.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
