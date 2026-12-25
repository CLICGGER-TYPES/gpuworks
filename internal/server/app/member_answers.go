//go:build linux && dqlite

package app

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/obsfan"
)

// The server's own answers to another member's question on the member route
// (memberAnswerer, member_ask.go). Only a cluster member is asked, so they
// are built only where the member route is.

// ownBundleAnswerer is the server's own answerer for name, nil when it has
// none: only a cluster member's diagnostics answer.
func (a *App) ownBundleAnswerer(name string) MemberAnswerer {
	if name != diagnostics.PeerRouterModule || a.bundles == nil || a.bundles.Local == nil {
		return nil
	}
	local := a.bundles.Local
	return func(_ context.Context, question []byte) ([]byte, error) {
		return local.AnswerBundles(question, MemberQuestionLimit)
	}
}

// ownObservabilityAnswerer is this member's answer to another member's
// question about its logs, metrics or request records; nil for any other
// name.
func (a *App) ownObservabilityAnswerer(name string) MemberAnswerer {
	if a.obs == nil || (name != obsfan.LogsModule && name != obsfan.MetricsModule && name != obsfan.RequestsModule && name != obsfan.ReplicaInventoryModule) {
		return nil
	}
	fan := a.obs.fan
	return func(ctx context.Context, question []byte) ([]byte, error) {
		return fan.Answer(ctx, name, question, MemberQuestionLimit)
	}
}
