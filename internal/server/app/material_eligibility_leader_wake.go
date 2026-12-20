//go:build linux && dqlite

package app

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// setLeaderWatch attaches the database node's leadership watch so a failed or
// interrupted proof retries promptly once a new leader is observed instead of
// waiting out the full stretched retry interval (GWKS-966). No-op after Run
// starts.
func (e *materialEligibility) setLeaderWatch(watch func() (cluster.NodeLeader, <-chan struct{})) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running || e.stopped {
		return
	}
	e.leaderWatch = watch
}

func (e *materialEligibility) watchLeader() (cluster.NodeLeader, <-chan struct{}) {
	if e == nil {
		return cluster.NodeLeader{}, nil
	}
	e.mu.Lock()
	watch := e.leaderWatch
	e.mu.Unlock()
	if watch == nil {
		return cluster.NodeLeader{}, nil
	}
	return watch()
}

// waitRetry waits until tick fires, ctx ends, or a new database leader is
// observed after before (the snapshot taken before the attempt started). A
// member holding a definitive member refusal (revoked, identity conflict,
// superseded) keeps its normal retry interval and never wakes early.
func (e *materialEligibility) waitRetry(ctx context.Context, tick <-chan time.Time, before cluster.NodeLeader) bool {
	if e == nil {
		select {
		case <-ctx.Done():
			return false
		case <-tick:
			return true
		}
	}
	e.mu.Lock()
	watch := e.leaderWatch
	refused := e.refusal != ""
	e.mu.Unlock()
	if watch == nil || refused {
		select {
		case <-ctx.Done():
			return false
		case <-tick:
			return true
		}
	}
	for {
		cur, ch := watch()
		if cur.Known && (cur.Epoch != before.Epoch || cur.IdentityEpoch != before.IdentityEpoch) {
			return ctx.Err() == nil
		}
		if ch == nil {
			select {
			case <-ctx.Done():
				return false
			case <-tick:
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick:
			return true
		case <-ch:
		}
	}
}
