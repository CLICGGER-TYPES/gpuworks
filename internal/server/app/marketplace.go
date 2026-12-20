package app

import (
	"context"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

type marketplaceWorkers struct {
	// Only writable, opted-in servers start synchronization.
	syncMarketplace func(context.Context)
}

func (a *App) configuredSources(files *packages.Store, generation bool, readPrivateHosts func() []string) api.OutsideSources {
	st := a.store
	outside := outsideSources(st, readPrivateHosts, a.cfg.Distribution, a.cfg.OutsideTransport)
	cfg := marketplace.OfflineConfig{Directory: filepath.Join(a.cfg.DataDir, "marketplace"), ReadOnly: generation,
		Imports: communityImports{st: st, files: files, log: a.log}}
	transport := outbound.TransportWithPrivateHosts(func() (proto.NetworkConfig, error) { return planning.ControlPlaneNetwork(st) }, readPrivateHosts)
	previews, err := marketplace.OpenConfigured(context.Background(), st, deployment.CommunityInventory{Store: st}, cfg, transport)
	if err != nil {
		a.log.Warn("marketplace configuration unavailable", "err", err)
	}
	if previews != nil {
		outside.Marketplace = previews
		if previews.OnlineEnabled() {
			a.syncMarketplace = previews.RunCatalogSync
		}
	}
	return outside
}
