package api

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// memoryScope returns the current leadership term's origin on a control-plane
// cluster member, or the zero value on a single server (ADR 0120 decision 8).
func (a *apiHandlers) memoryScope() dto.MemoryScope {
	if a.d.Health.LeaderTermSince == nil {
		return dto.MemoryScope{}
	}
	since := a.d.Health.LeaderTermSince()
	if since.IsZero() {
		return dto.MemoryScope{}
	}
	t := since.UTC()
	return dto.MemoryScope{Since: &t, SinceReason: dto.MemorySinceLeaderChange}
}

// leaderChangeNoticeFor is how long the console raises an unplanned change.
const leaderChangeNoticeFor = 24 * time.Hour

// raisesLeaderChange reports whether the console raises change above its
// pages at now: an unplanned one, until it is leaderChangeNoticeFor old.
func raisesLeaderChange(change messages.LeaderChange, now time.Time) bool {
	return change.Notice() && now.Sub(change.At) <= leaderChangeNoticeFor
}

// leaderChange is why this member leads, for a platform administrator while
// a leadership term runs; nil when no other member led before it. It reads
// this process's memory only.
func (a *apiHandlers) leaderChange(viewer auth.Claims) *dto.LeaderChange {
	if !viewer.PlatformAdministrator() || a.memoryScope().Since == nil {
		return nil
	}
	node, ok := a.d.Store.DatabaseHandoverNode()
	if !ok {
		return nil
	}
	change, ok := node.Changes.Current()
	if !ok {
		return nil
	}
	return &dto.LeaderChange{
		At:             change.At.UTC(),
		Notice:         raisesLeaderChange(change, time.Now().UTC()),
		ProductMessage: dto.ProductMessage{Code: change.Code, Params: change.Params(), Message: change.Fallback()},
	}
}
