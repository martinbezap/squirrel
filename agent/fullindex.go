package agent

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/store"
)

// runningIndex is a full index running beside the loop.
type runningIndex struct {
	volume string
	done   chan struct{}
}

func fullIndexCadence(cfg *config.Config) time.Duration {
	if cfg.Agent == nil {
		return 0
	}
	return cfg.Agent.FullIndexEvery
}

// evaluateFullIndex starts the next full index that is due beside the loop, one
// at a time. The volumes take turns. One whose sync is queued or running waits:
// the index gate would refuse a queued sync.
func (s *scheduler) evaluateFullIndex(ctx context.Context) {
	if s.fullIndexEvery == 0 {
		return
	}
	previous := ""
	if running := s.fullIndex; running != nil {
		select {
		case <-running.done:
			previous = running.volume
		default:
			return
		}
	}
	for _, name := range namesAfter(sortedVolumeNames(s.volumes), previous) {
		if ctx.Err() != nil || s.startFullIndexIfDue(ctx, s.volumes[name]) {
			return
		}
	}
}

func (s *scheduler) startFullIndexIfDue(ctx context.Context, vol *config.Volume) bool {
	if slices.ContainsFunc(vol.SyncTo, func(dest string) bool { return s.dispatch.inFlight(dest, vol.Name) }) {
		return false
	}
	v, err := s.resolveVolume(ctx, vol.Name, vol.Path)
	if err != nil {
		s.logger.Error("scheduler.error", "kind", "index", "volume", vol.Name, "err", err.Error())
		return false
	}
	due, err := s.fullIndexDue(ctx, v.ID)
	if err != nil {
		s.logger.Error("scheduler.error", "kind", "index", "volume", vol.Name, "err", err.Error())
		return false
	}
	if !due {
		return false
	}
	running := &runningIndex{volume: vol.Name, done: make(chan struct{})}
	s.fullIndex = running
	go func() {
		defer close(running.done)
		s.executeIndex(ctx, vol, v.ID, "full", false)
	}()
	return true
}

// fullIndexDue counts from the last index of the volume that read every file,
// whoever started it. One that was cancelled starts again at once.
func (s *scheduler) fullIndexDue(ctx context.Context, volumeID int64) (bool, error) {
	r, err := s.store.LatestFinishedFullIndex(ctx, volumeID)
	if store.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup last full index: %w", err)
	}
	wait := s.fullIndexEvery
	if r.Status == store.RunStatusFailed {
		wait = min(wait, failedRetryAfter)
	}
	return s.waitedOut(endOf(r), wait), nil
}

func (s *scheduler) waitForFullIndex() {
	if s.fullIndex != nil {
		<-s.fullIndex.done
	}
}
