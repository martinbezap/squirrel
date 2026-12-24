package offload

import (
	"context"
	"errors"
	"fmt"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// KitRefusal says why an encrypted destination can't be relied on, given its
// key file and the last kit check, or "" when the check lists exactly the keys
// the file holds. status.KitRefusal is the one to pass.
type KitRefusal func(keyFile string, check store.KitCheck) string

// kitFailures refuses each required target that squirrel encrypts while the
// last kit check does not list exactly the keys of its key file.
func kitFailures(ctx context.Context, s *store.Store, require []string, dests map[string]*config.Destination, refusal KitRefusal) (map[string]Failure, error) {
	check, err := s.LatestKitCheck(ctx)
	if err != nil {
		return nil, err
	}
	failures := map[string]Failure{}
	for _, target := range require {
		d := dests[target]
		if d == nil || !d.Encrypted {
			continue
		}
		if refusal == nil {
			return nil, errors.New("offload: no way to compare the kit check with the key file of an encrypted destination")
		}
		if why := refusal(d.KeyFile, check); why != "" {
			failures[target] = Failure{
				Target:  target,
				Kind:    FailureKitNotChecked,
				Summary: "encrypted, and no kit check covers the key file as it is now",
				Advice:  why,
				Detail:  fmt.Sprintf("key file %s", d.KeyFile),
			}
		}
	}
	return failures, nil
}
