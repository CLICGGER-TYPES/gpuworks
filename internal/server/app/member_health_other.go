//go:build !linux || !dqlite

package app

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// memberHealthAnswers is nil without the cluster runtime: no server is a
// member, and /api/v1/healthz is the server's health alone.
func (a *App) memberHealthAnswers() func(context.Context) dto.MemberAnswers { return nil }

// memberClusterClock is nil without the cluster runtime: no server is a
// member, so credential checks use the process's local wall clock.
func (a *App) memberClusterClock() func() time.Time { return nil }

// watchLeaderEventStream is nil without the cluster runtime: a single server
// has no leadership transitions to end open /api/v1/events streams on.
func (a *App) watchLeaderEventStream() func() (<-chan struct{}, bool) { return nil }

func (a *App) stopLeaderEventStreams() {}
