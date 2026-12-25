package app

import (
	"context"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/controller"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// apiRouter builds the API router and keeps it for RouteInventory.
func (a *App) apiRouter(deps api.Deps, policy auth.SessionPolicy) http.Handler {
	a.routes = api.Router(deps, policy)
	return a.routes
}

// RouteInventory lists the routes this server's API serves
// (api.RouteInventory): contract tests compare it with the community
// server's.
func (a *App) RouteInventory() ([]string, error) { return api.RouteInventory(a.routes) }

// Store exposes the store (used by CLI subcommands like migrate).
func (a *App) Store() *store.Store { return a.store }

// Hub exposes the agent hub. Test harnesses use it to assert connection-level
// facts (e.g. per-node data-lane attach state) that have no REST surface.
func (a *App) Hub() *hub.Hub { return a.hub }

// SetControllerRetryPolicy is intentionally small and test-oriented: L1
// harnesses need to exercise bounded failure recovery without waiting for the
// production 15-second backoff. It does not alter the default configuration.
// The recoverable instances of Host.NodeFleetWork are counted with the same
// attempt cap, which they read from the controller.
func (a *App) SetControllerRetryPolicy(backoff time.Duration, maxAttempts int) {
	a.ctrl.Retries().Set(backoff, maxAttempts)
}

// SetControllerOfflineGrace shortens how long a multi-node rank's node may
// stay offline before its generation fails, for integration tests of a lost
// node; normal applications keep the controller's default.
func (a *App) SetControllerOfflineGrace(grace time.Duration) {
	a.ctrl.Configure(controller.WithOfflineGrace(grace))
}

// SetControllerStartTimeout shortens the agent health budget for integration
// tests; normal applications retain the controller's production default.
func (a *App) SetControllerStartTimeout(seconds int) {
	a.ctrl.Configure(controller.WithStartTimeout(seconds))
}

// SetControllerEnginePorts assigns the host-port range used for engine
// instances. It is intended for hermetic test harnesses; production callers
// should retain the controller's default range.
func (a *App) SetControllerEnginePorts(start, end int) {
	a.ctrl.Configure(controller.WithEnginePorts(start, end))
}

// DialServerAgent establishes an authenticated server_dial session. It is
// used by integration harnesses and follows the same hub path as the API.
func (a *App) DialServerAgent(ctx context.Context, addr, token string) error {
	return a.hub.DialAgentWithSecret(ctx, addr, token)
}

// LoopbackURL is the base URL this server answers on over 127.0.0.1, for a
// caller in the same process that has to reach it the way a client would.
func (a *App) LoopbackURL() string { return a.serverSettings().LoopbackURL() }
