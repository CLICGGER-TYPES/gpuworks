//go:build !linux || !dqlite

package app

import "context"

func (a *App) runClusterAdmissionRelease(ctx context.Context) {
	<-ctx.Done()
}
