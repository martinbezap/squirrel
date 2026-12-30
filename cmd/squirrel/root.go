package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// newRootCmd builds the top-level `squirrel` cobra command and attaches
// the subcommands. Each subcommand lives in its own file in this package.
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:          "squirrel",
		Short:        "Local content-addressed file indexer",
		SilenceUsage: true,
		// Bare `squirrel` (no subcommand) opens the TUI when stdin and stdout
		// are both attached to a terminal; otherwise it falls through to the
		// usual cobra help output. This keeps `squirrel | grep ...` and
		// scripts that invoke the binary unchanged while making the
		// interactive entry point one keystroke shorter.
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && stdinIsTTY() {
				return runTUI(cmd)
			}
			return cmd.Help()
		},
	}

	// --db default is left empty: the resolved value comes from (in order)
	// the flag, the config file's db field, and finally fallbackDBPath().
	// Leaving it empty here lets us tell "the user passed --db" apart from
	// "use the built-in default."
	root.PersistentFlags().String("db", "", "SQLite database path (overrides config and default)")

	defaultCfg, _ := config.DefaultPath()
	root.PersistentFlags().String("config", defaultCfg, "squirrel config file path")

	root.AddCommand(newIndexCmd())
	root.AddCommand(newQueryCmd())
	root.AddCommand(newRunsCmd())
	root.AddCommand(newVolumesCmd())
	root.AddCommand(newStatusCmd())
	root.AddCommand(newSyncCmd())
	root.AddCommand(newRestoreCmd())
	root.AddCommand(newOffloadCmd())
	root.AddCommand(newDeleteCmd())
	root.AddCommand(newReplaceCmd())
	root.AddCommand(newTombstoneCmd())
	root.AddCommand(newAgentCmd())
	root.AddCommand(newVerifyCmd())
	root.AddCommand(newTUICmd())
	root.AddCommand(newDBCmd())
	root.AddCommand(newConfigCmd())
	root.AddCommand(newNodeCmd())
	root.AddCommand(newDestinationCmd())
	root.AddCommand(removedCmd("recover"))
	root.AddCommand(newKeyCmd())
	root.AddCommand(newVersionCmd())
	root.AddCommand(removedCmd("audit"))
	root.AddCommand(removedCmd("hooks"))
	root.AddCommand(removedPeerSyncCmd())
	return root
}

// fallbackDBPath returns the index path to use when neither --db nor the config
// supplies one: $HOME/.squirrel/index.db. A config the user named has to supply
// it, so for such a config this is an error.
func fallbackDBPath(cmd *cobra.Command, cfg *config.Config) (string, error) {
	if cfg != nil && configNamed(cmd) {
		return "", fmt.Errorf("%s sets no `db`: set it to the path of its index, or name the index with --db", cfg.Path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve default db path: %w", err)
	}
	return filepath.Join(home, ".squirrel", "index.db"), nil
}

// requireConfig is the helper for subcommands that cannot function without
// a config (sync, restore, index). On the MissingError path it produces a
// user-facing error pointing at the resolved path, so users without a
// config file get told where to create one rather than a bare ENOENT.
func requireConfig(cmd *cobra.Command) (*config.Config, error) {
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(path)
	if err == nil {
		return cfg, nil
	}
	if missing, ok := errors.AsType[*config.MissingError](err); ok {
		return nil, fmt.Errorf("no config at %s — create one (see README for an example)", missing.Path)
	}
	return nil, err
}

// configNamed reports whether the user named the config file, with --config or
// SQUIRREL_CONFIG.
func configNamed(cmd *cobra.Command) bool {
	return cmd.Flags().Changed("config") || os.Getenv(config.EnvVar) != ""
}

// tryLoadConfig returns the parsed Config or nil if the file does not
// exist *and* the user named none. For a file the user named, a missing
// one is an error: silent degradation on a typo'd path would hide the
// user's intent. Real parse failures (syntactically invalid TOML, unknown
// fields) always propagate.
// Subcommands that operate on the DB without needing config — query,
// runs, volumes — call this so they pick up config.DB if a config exists
// without making the config mandatory.
func tryLoadConfig(cmd *cobra.Command) (*config.Config, error) {
	path, err := cmd.Flags().GetString("config")
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(path)
	if err != nil {
		if config.IsMissing(err) && !configNamed(cmd) {
			return nil, nil
		}
		return nil, err
	}
	return cfg, nil
}

// openStore resolves the database path with --db > config.db > default
// precedence, ensures the parent directory exists, and opens the SQLite
// store. cfg may be nil for subcommands that don't load the config.
func openStore(cmd *cobra.Command, cfg *config.Config) (*store.Store, error) {
	dbPath, err := resolveDBPath(cmd, cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}
	var opts store.OpenOptions
	if cfg != nil {
		opts.NodeName = cfg.NodeName
	}
	s, err := store.OpenWithOptions(dbPath, opts)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		warnOrphanVolumes(cmd, s, cfg)
	}
	return s, nil
}

// warnOrphanVolumes prints a stderr advisory for each volume that exists
// in the DB but isn't declared in the current config. This catches the
// "I removed a volume from config but the DB rows are still around"
// case so the user notices state drift. Errors during the listing are
// swallowed — this is a diagnostic, not a hard prerequisite.
func warnOrphanVolumes(cmd *cobra.Command, s *store.Store, cfg *config.Config) {
	vols, err := s.ListVolumes(cmd.Context())
	if err != nil {
		return
	}
	for _, v := range vols {
		if _, ok := cfg.Volumes[v.Name]; ok {
			continue
		}
		fmt.Fprintf(cmd.ErrOrStderr(),
			"warning: volume %q exists in the index but is not declared in %s\n",
			v.Name, cfg.Path)
	}
}

func resolveDBPath(cmd *cobra.Command, cfg *config.Config) (string, error) {
	if flag, err := cmd.Flags().GetString("db"); err != nil {
		return "", err
	} else if flag != "" {
		return flag, nil
	}
	if cfg != nil && cfg.DB != "" {
		return cfg.DB, nil
	}
	return fallbackDBPath(cmd, cfg)
}
