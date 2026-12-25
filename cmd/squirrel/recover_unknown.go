package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
	"github.com/mbertschler/squirrel/volmark"
)

// copiesOffered bounds the index copies named for a volume.
const copiesOffered = 3

// unknownVolumes returns an error for each of the volumes, which nothing came
// back to, that the installed index records no successful sync of to the
// destination. A volume synced while it was empty has one.
func unknownVolumes(cmd *cobra.Command, cfg *config.Config, plan recoverPlan, volumes []string) ([]error, error) {
	s, err := openStore(cmd, cfg)
	if err != nil {
		return nil, err
	}
	defer s.Close()

	var out []error
	for _, name := range volumes {
		v, err := s.GetVolumeByName(cmd.Context(), name)
		if err != nil {
			return nil, fmt.Errorf("look up volume %q: %w", name, err)
		}
		_, err = s.LatestSuccessfulSyncRun(cmd.Context(), v.ID, plan.dest.Name, store.PushToDestination)
		switch {
		case store.IsNotFound(err):
			out = append(out, fmt.Errorf("restore %s: nothing restored. The installed index doesn't know its files, because it records no successful sync of it to %s. %s",
				name, plan.dest.Name, whatToTry(cfg.Volumes[name], plan)))
		case err != nil:
			return nil, fmt.Errorf("look up the syncs of volume %q: %w", name, err)
		}
	}
	return out, nil
}

// whatToTry says where else the files of a volume the installed index doesn't
// know may come from.
func whatToTry(vol *config.Volume, plan recoverPlan) string {
	if holdsFiles(vol.Path) {
		return "Its folder already holds files, which stay: if an earlier recover restored them, it is done."
	}
	var own, others []sync.IndexSnapshot
	for _, s := range plan.snapshots {
		switch {
		case s == plan.chosen:
		case s.Volume == vol.Name:
			own = append(own, s)
		default:
			others = append(others, s)
		}
	}
	if len(own) == 0 {
		return fmt.Sprintf("%s holds no index copy of it to try, as when it was never synced there.", plan.dest.Name)
	}
	offered := append(own, others...)
	var b strings.Builder
	fmt.Fprintf(&b, "Try another index copy, and keep the agent stopped and don't index or sync %s until one has restored it:\n", vol.Name)
	for _, s := range offered[:min(len(offered), copiesOffered)] {
		fmt.Fprintf(&b, "    squirrel recover --from %s --snapshot %s --execute   (%s, %s)\n", plan.dest.Name, s.Name, s.Volume, snapshotAge(s, time.Now()))
	}
	if more := len(offered) - copiesOffered; more > 0 {
		fmt.Fprintf(&b, "    … and %d more, which `squirrel recover --from %s` lists\n", more, plan.dest.Name)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func holdsFiles(path string) bool {
	entries, err := os.ReadDir(path)
	return err == nil && slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() != volmark.MarkerName })
}
