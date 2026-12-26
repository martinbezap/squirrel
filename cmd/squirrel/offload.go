package main

import (
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/offload"
	"github.com/mbertschler/squirrel/status"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

// newOffloadCmd returns the `squirrel offload <volume> [path...]` cobra
// command: delete the local bytes of files whose content is provably
// durable on every target the volume's offload_requires policy names.
// Paths are volume-relative files or directory prefixes; --older-than
// narrows by indexed mtime and combines with paths. At least one of the
// two selectors is required, and a volume without an offload_requires
// policy is refused outright.
func newOffloadCmd() *cobra.Command {
	var flags offloadFlags
	cmd := &cobra.Command{
		Use:   "offload <volume> [path...]",
		Short: "Delete local bytes whose content is durable on every required target",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runOffload(cmd, args[0], args[1:], flags)
		},
	}
	cmd.Flags().StringVar(&flags.olderThan, "older-than", "", "only files whose indexed mtime is older than this duration (Go durations like 720h, or whole days like 90d)")
	cmd.Flags().BoolVar(&flags.dryRun, "dry-run", false, "report the durability gate decisions without deleting anything")
	cmd.Flags().BoolVar(&flags.perFile, "per-file", false, "also list every blocked file with its own gate reasons (refusals are aggregated by target and cause otherwise)")
	cmd.Flags().BoolVar(&flags.trustLastSync, "dangerously-trust-last-sync", false, "look at no destination and ask no machine: trust what the last sync recorded, so that a loss there since then deletes the last copy")
	return cmd
}

// offloadFlags are the flags of one offload invocation.
type offloadFlags struct {
	olderThan     string
	dryRun        bool
	perFile       bool
	trustLastSync bool
}

func runOffload(cmd *cobra.Command, volumeName string, paths []string, flags offloadFlags) error {
	cfg, err := requireConfig(cmd)
	if err != nil {
		return err
	}
	vol, ok := cfg.Volumes[volumeName]
	if !ok {
		return fmt.Errorf("unknown volume %q (declare it in %s)", volumeName, cfg.Path)
	}
	if len(vol.OffloadRequires) == 0 {
		return fmt.Errorf("volume %q has no offload_requires policy in %s; offload refuses to delete without an explicit list of required targets", volumeName, cfg.Path)
	}
	olderThan, err := parseOlderThan(flags.olderThan)
	if err != nil {
		return err
	}

	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	keyRefusal, err := status.KeyRefusal(cmd.Context(), s, keys.Path(cfg.Path))
	if err != nil {
		return err
	}
	opts := offload.Options{
		Name:           volumeName,
		Paths:          paths,
		OlderThan:      olderThan,
		Require:        vol.OffloadRequires,
		RequireDests:   cfg.Destinations,
		Machines:       machineAskers(cfg),
		Looks:          destinationLooks(cfg, vol.Path),
		KeyRefusal:     keyRefusal,
		MaxEvidenceAge: vol.OffloadMaxEvidenceAge,
		DryRun:         flags.dryRun,
	}
	return offloadAndReport(cmd, s, vol.Path, opts, flags)
}

func offloadAndReport(cmd *cobra.Command, s *store.Store, root string, opts offload.Options, flags offloadFlags) error {
	var unlooked []offload.Unlooked
	if flags.trustLastSync {
		opts.TrustLastSync = func(targets []offload.Unlooked) {
			unlooked = targets
			printTrustWarning(cmd.ErrOrStderr(), targets)
		}
	}
	rep, err := offload.Offload(cmd.Context(), s, root, opts)
	printOffloadReport(cmd.OutOrStdout(), cmd.ErrOrStderr(), rep, flags.dryRun, flags.perFile)
	if unlooked != nil {
		printTrustWarning(cmd.ErrOrStderr(), unlooked)
	}
	if err != nil {
		return err
	}
	if rep.Errors > 0 {
		return fmt.Errorf("%d file(s) failed during offload", rep.Errors)
	}
	return nil
}

// destinationLooks returns, per declared destination, the way offload looks at
// it before it frees files of the folder at source.
func destinationLooks(cfg *config.Config, source string) map[string]offload.Look {
	out := make(map[string]offload.Look, len(cfg.Destinations))
	for name, dest := range cfg.Destinations {
		out[name] = sync.DestinationLook(dest, source)
	}
	return out
}

// machineAskers returns, per declared node, the way offload asks it which
// files it still has.
func machineAskers(cfg *config.Config) map[string]offload.AskHeld {
	out := make(map[string]offload.AskHeld, len(cfg.Nodes))
	for name, node := range cfg.Nodes {
		out[name] = sync.HeldAsker(node)
	}
	return out
}

// olderThanDaysRE accepts the whole-day shorthand (e.g. "90d") that
// time.ParseDuration lacks.
var olderThanDaysRE = regexp.MustCompile(`^(\d+)d$`)

// parseOlderThan parses the --older-than flag: empty means no age
// selector, "<n>d" means n whole days, anything else must parse as a
// positive Go duration.
func parseOlderThan(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	var d time.Duration
	if m := olderThanDaysRE.FindStringSubmatch(s); m != nil {
		days, err := strconv.Atoi(m[1])
		if err != nil {
			return 0, fmt.Errorf("--older-than %q: %w", s, err)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		d, err = time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("--older-than %q: %w (use a Go duration like 720h, or whole days like 90d)", s, err)
		}
	}
	if d <= 0 {
		return 0, fmt.Errorf("--older-than must be a positive duration, got %s", s)
	}
	return d, nil
}
