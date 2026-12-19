//go:build !linux || !dqlite

package app

import "gpuworks.ai/gpuworks/internal/server/api"

func (a *App) storageCritical() bool { return false }

func (a *App) storageHeadroomBannerSource() api.BannerSource { return nil }
