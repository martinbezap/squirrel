package main

import (
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
	"github.com/mbertschler/squirrel/sync"
)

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
			out = append(out, fmt.Errorf("restore %s: nothing restored. The installed index doesn't know its files, because it records no successful sync of it to %s. "+
				"If an earlier recover already restored %s, its files are still there and nothing is missing. %s",
				name, plan.dest.Name, name, whatToTry(name, plan)))
		case err != nil:
			return nil, fmt.Errorf("look up the syncs of volume %q: %w", name, err)
		}
	}
	return out, nil
}

// whatToTry offers the newest index copy of the volume's own that isn't the
// installed one.
func whatToTry(volume string, plan recoverPlan) string {
	list := fmt.Sprintf("`squirrel recover --from %s` lists all index copies.", plan.dest.Name)
	i := slices.IndexFunc(plan.snapshots, func(s sync.IndexSnapshot) bool { return s.Volume == volume && s != plan.chosen })
	if i < 0 {
		return fmt.Sprintf("%s holds no other index copy of %s. %s", plan.dest.Name, volume, list)
	}
	return fmt.Sprintf("Otherwise keep the agent stopped, don't index or sync %s, and try its newest other index copy:\n"+
		"    squirrel recover --from %s --snapshot %s --execute\n%s", volume, plan.dest.Name, plan.snapshots[i].Name, list)
}
