package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/mbertschler/squirrel/store"
)

// silentSessionLimit is how long a session may go without a call before the
// receiver takes its sender for gone, and how long an upload may go without a
// byte. A healthy sender is silent while it reads its index, while a /plan body
// travels and while files fail to open or read; it gives up on a stalled upload
// itself after ten minutes.
const silentSessionLimit = time.Hour

// sessionSweepEvery is how often the agent looks for sessions to end.
const sessionSweepEvery = time.Minute

func (s *Server) startSessionSweepLoop(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.router.runSweepLoop(ctx)
	}()
}

func (r *peerSyncRouter) runSweepLoop(ctx context.Context) {
	ticker := time.NewTicker(min(sessionSweepEvery, r.silenceLimit/4))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.endAbandonedSessions(ctx)
		}
	}
}

// endAbandonedSessions ends every session without a call in progress whose
// sender has been silent for the limit, or whose run someone else has ended, as
// `squirrel runs fail` does.
func (r *peerSyncRouter) endAbandonedSessions(ctx context.Context) {
	for _, idle := range r.idleSessions() {
		if time.Since(idle.since) < r.silenceLimit && !r.runEnded(ctx, idle.sess) {
			continue
		}
		if r.takeIfStillIdle(idle) {
			r.endSession(context.WithoutCancel(ctx), idle.sess,
				fmt.Sprintf("no call from %s for %s", idle.sess.initiatorNodeName, r.silenceLimit))
			r.releaseVolumeLock(idle.sess.volumeID)
		}
	}
}

type idleSession struct {
	sess  *peerSession
	since time.Time
}

func (r *peerSyncRouter) idleSessions() []idleSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []idleSession
	for _, sess := range r.sessions {
		if sess.active == 0 {
			out = append(out, idleSession{sess: sess, since: sess.idleSince})
		}
	}
	return out
}

// takeIfStillIdle removes the session unless a call has come in since it was
// seen idle, so a late call finds either the session or nothing.
func (r *peerSyncRouter) takeIfStillIdle(idle idleSession) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess := idle.sess
	if r.sessions[sess.receiverRunID] != sess || sess.active > 0 || !sess.idleSince.Equal(idle.since) {
		return false
	}
	delete(r.sessions, sess.receiverRunID)
	return true
}

// claimVolume takes the volume's lock for a session initiator is about to
// open. A sender runs one sync of a folder at a time, so a session of its own
// without a call in progress is one it has left: that session is taken out for
// the caller to end, and the lock passes on. ok is false when the volume stays
// busy.
func (r *peerSyncRouter) claimVolume(volumeID int64, initiator string) (left *peerSession, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.locks[volumeID] {
		r.locks[volumeID] = true
		return nil, true
	}
	for id, sess := range r.sessions {
		if sess.volumeID == volumeID && sess.initiatorNodeName == initiator && sess.active == 0 {
			delete(r.sessions, id)
			return sess, true
		}
	}
	return nil, false
}

func (r *peerSyncRouter) runEnded(ctx context.Context, sess *peerSession) bool {
	run, err := r.srv.store.GetRun(ctx, sess.receiverRunID)
	if err != nil {
		r.srv.cfg.Logger.Warn("sync.session.lookup_failed", "run_id", sess.receiverRunID, "err", err.Error())
		return false
	}
	return run.Status != store.RunStatusRunning
}

// endSession closes a taken session as for a sender that gives up, so the run
// fails and keeps the files that arrived. A run that has ended already takes no
// more files and keeps its record. The volume stays locked, for the caller to
// release or pass on.
func (r *peerSyncRouter) endSession(ctx context.Context, sess *peerSession, why string) {
	defer r.discardIncoming(sess)
	sess.endReason = "ended by the receiving agent: " + why
	r.srv.cfg.Logger.Warn("sync.session.ended", "run_id", sess.receiverRunID, "peer", sess.initiatorNodeName)
	committed, err := r.closeSession(ctx, sess, store.RunStatusFailed, nil)
	if err != nil {
		r.finalizeFailedClose(ctx, sess.receiverRunID, committed, err)
	}
}
