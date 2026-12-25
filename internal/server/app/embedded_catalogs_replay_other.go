//go:build !linux || !dqlite

package app

import "context"

// clusterBuildChecker returns nil on builds without the cluster runtime unless
// a unit test injects a check override.
func (a *App) clusterBuildChecker() func(context.Context) clusterBuildCheck {
	return a.catalogReplay.checkBuilds
}
