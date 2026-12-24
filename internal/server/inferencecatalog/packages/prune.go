package packages

import (
	"context"
	"log/slog"
)

// CatalogReferences includes both installed originals and runtime packages.
type CatalogReferences interface {
	PruneCommunityStages(context.Context) error
	CommunityReceivedDigests() ([]string, error)
	CatalogPackageReferencesForGC(context.Context) ([]string, error)
}

// PruneUnreferenced runs at startup before catalog writers are admitted.
// A failed reference lookup leaves that set of files untouched.
func (s *Store) PruneUnreferenced(ctx context.Context, st CatalogReferences, log *slog.Logger) {
	if err := st.PruneCommunityStages(ctx); err != nil {
		log.Warn("prune expired deployment stages", "error", err)
	}
	if received, err := st.CommunityReceivedDigests(); err != nil {
		log.Warn("list original catalog files during startup", "error", err)
	} else if err = s.PruneReceived(received); err != nil {
		log.Warn("prune original catalog files during startup", "error", err)
	}
	if referenced, referenceErr := st.CatalogPackageReferencesForGC(ctx); referenceErr != nil {
		log.Warn("list referenced inference catalog packages during startup", "error", referenceErr)
	} else if removed, pruneErr := s.Prune(referenced); pruneErr != nil {
		log.Warn("prune inference catalog packages during startup", "error", pruneErr)
	} else if len(removed) > 0 {
		log.Info("pruned unreferenced inference catalog packages during startup", "count", len(removed))
	}
}
