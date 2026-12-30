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
// back to, unless the installed index records a successful sync of it to the
// destination and no file of it, as for one synced while it was empty.
func unknownVolumes(cmd *cobra.Command, cfg *config.Config, plan wholeComputerPlan, volumes []string) ([]error, error) {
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
		_, unsynced := s.LatestSuccessfulSyncRun(cmd.Context(), v.ID, plan.dest.Name, store.PushToDestination)
		if unsynced != nil && !store.IsNotFound(unsynced) {
			return nil, fmt.Errorf("look up the syncs of volume %q: %w", name, unsynced)
		}
		deleted, err := s.CountMissingFilesInVolume(cmd.Context(), v.ID)
		if err != nil {
			return nil, err
		}
		switch {
		case unsynced != nil:
			out = append(out, fmt.Errorf("restore %s: nothing restored. The installed index doesn't know its files, because it records no successful sync of it to %s. "+
				"If an earlier `restore --whole-computer` already restored %s, its files are still on disk, and `squirrel index %s` records them. %s",
				name, plan.dest.Name, name, name, whatToTry(name, plan, "other", plan.snapshots)))
		case deleted > 0:
			older := plan.snapshots[slices.Index(plan.snapshots, plan.chosen)+1:]
			out = append(out, fmt.Errorf("restore %s: nothing restored. The installed index records its %d file(s) as deleted. If you deleted them yourself, nothing is missing. %s",
				name, deleted, whatToTry(name, plan, "older", older)))
		}
	}
	return out, nil
}

// whatToTry offers the newest of the copies that is the volume's own and isn't
// the installed one. which says what the copies are next to the installed one.
func whatToTry(volume string, plan wholeComputerPlan, which string, copies []sync.IndexSnapshot) string {
	list := fmt.Sprintf("`squirrel restore --whole-computer --from %s` lists all index copies.", plan.dest.Name)
	i := slices.IndexFunc(copies, func(s sync.IndexSnapshot) bool { return s.Volume == volume && s != plan.chosen })
	if i < 0 {
		return fmt.Sprintf("%s holds no %s index copy of %s. %s", plan.dest.Name, which, volume, list)
	}
	return fmt.Sprintf("Otherwise keep the agent stopped, don't index or sync %s, and try this %s index copy:\n"+
		"    squirrel restore --whole-computer --from %s --snapshot %s --execute\n%s", volume, which, plan.dest.Name, copies[i].Name, list)
}
