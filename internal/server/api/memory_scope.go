package api

import "gpuworks.ai/gpuworks/internal/server/api/dto"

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
