package app

import (
	"context"
	"log/slog"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// applyAssemblyState runs startup state preparation during assembleBusiness.
// On a server that owns its store it runs the full applyStartupState; on a
// cluster member's business generation it materializes this binary's embedded
// inference catalog package locally without modifying the database (ADR 0151
// decision 3), leaving database catalog references to the leader once all
// members match builds (decisions 1-2).
func applyAssemblyState(cfg Config, st *store.Store, catalogPackages *packages.Store, generation bool, log *slog.Logger) error {
	if generation {
		return materializeEmbeddedCatalogPackage(catalogPackages)
	}
	return applyStartupState(cfg, st, catalogPackages, log)
}

// materializeEmbeddedCatalogPackage writes this binary's embedded inference
// catalog package into catalogPackages without touching the database.
func materializeEmbeddedCatalogPackage(catalogPackages *packages.Store) error {
	embeddedCatalog, embeddedDigest, err := seed.Package()
	if err != nil {
		return err
	}
	_, err = catalogPackages.PutLoaded(embeddedCatalog, embeddedDigest)
	return err
}

// applyStartupState brings the database and the catalog package files to
// what this binary expects, before anything reads them. It runs once per
// start of a server that owns its store.
func applyStartupState(cfg Config, st *store.Store, catalogPackages *packages.Store, log *slog.Logger) error {
	embedded, err := startEmbeddedCatalogs(st, log)
	if err != nil {
		return err
	}
	// Bring stored deployments to the current launch-configuration shape before
	// anything reads one. The controller launches instances straight from these
	// columns, so a row still in the old shape would be started from a
	// configuration that is missing values nobody merges in any more.
	if err := normalizeLaunchConfigs(st); err != nil {
		return err
	}
	// The stored priority switch is the one the deployment runs with: a
	// one-time step turns off rows an earlier create stored on where the
	// launch leaves it out, each with a timeline event, and records itself
	// done so later starts read nothing for it. On a cluster the leader runs
	// it as its term begins (databaseSteps).
	if err := turnOffUnrunPriorityScheduling(st, log); err != nil {
		return err
	}
	// Materialize the exact package embedded in this binary before updating the
	// database projection. A later server version then keeps this directory as
	// long as an older deployment or instance snapshot still references it.
	if err := materializeEmbeddedCatalogPackage(catalogPackages); err != nil {
		return err
	}
	if err := embedded.finish(st); err != nil {
		return err
	}
	// Express the configured model endpoint as site rules, the one place a
	// node's download addresses come from, so node downloads stay hermetic
	// without a second, implicit endpoint setting.
	if endpoint := strings.TrimSpace(cfg.ModelEndpoint); endpoint != "" {
		return ensureModelEndpointRules(st, endpoint)
	}
	return nil
}

// pruneCatalogPackages removes the package directories no deployment or
// instance snapshot references any more.
func pruneCatalogPackages(st *store.Store, catalogPackages *packages.Store, log *slog.Logger) {
	if err := st.PruneCommunityStages(context.Background()); err != nil {
		log.Warn("prune expired deployment stages", "error", err)
	}
	if received, err := st.CommunityReceivedDigests(); err != nil {
		log.Warn("list original catalog files during startup", "error", err)
	} else if err = catalogPackages.PruneReceived(received); err != nil {
		log.Warn("prune original catalog files during startup", "error", err)
	}
	if referenced, referenceErr := st.CatalogPackageReferencesForGC(context.Background()); referenceErr != nil {
		log.Warn("list referenced inference catalog packages during startup", "error", referenceErr)
	} else if removed, pruneErr := catalogPackages.Prune(referenced); pruneErr != nil {
		log.Warn("prune inference catalog packages during startup", "error", pruneErr)
	} else if len(removed) > 0 {
		log.Info("pruned unreferenced inference catalog packages during startup", "count", len(removed))
	}
}
