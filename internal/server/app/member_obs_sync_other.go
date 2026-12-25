//go:build !linux || !dqlite

package app

import "context"

// runObsReplication is a no-op outside control-plane cluster builds.
func (a *App) runObsReplication(context.Context) {}
