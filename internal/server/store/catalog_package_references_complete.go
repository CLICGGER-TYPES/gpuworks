//go:build linux && dqlite

package store

import (
	"context"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// CatalogPackageReferences is every catalog package a cluster member must
// hold, read from one bounded database snapshot, and the rows whose
// reference cannot be read.
type CatalogPackageReferences = materialmodel.CatalogPackageReferences

// CatalogPackageReferenceRow names one row by its kind ("inference model",
// "inference spec", "deployment" or "instance") and id; never by its value.
type CatalogPackageReferenceRow = materialmodel.CatalogPackageReferenceRow

// CompleteCatalogPackageReferences reads the catalog packages a cluster
// member must hold in bounded indexed keyset pages under ctx. Unlike
// ReferencedCatalogPackageDigests it does not drop a reference it cannot
// read without saying so: such a row is listed in Unreadable, so a member
// copying or proving packages knows its list left a row out. Package
// collection reads the references itself and still fails on such a row.
func (s *Store) CompleteCatalogPackageReferences(ctx context.Context) (CatalogPackageReferences, error) {
	var result CatalogPackageReferences
	references := map[string]struct{}{}
	for source := CatalogSourceInferenceModel; source < CatalogSourceCount; source++ {
		rows, _, err := s.CatalogPackageRowsSince(ctx, source, MaterialTableWatermark{})
		if err != nil {
			return CatalogPackageReferences{}, err
		}
		for _, row := range rows {
			if row.Unreadable {
				result.Unreadable = append(result.Unreadable, CatalogPackageReferenceRow{Kind: row.Kind, ID: row.ID})
				continue
			}
			for _, digest := range row.Digests {
				references[digest] = struct{}{}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return CatalogPackageReferences{}, err
	}
	result.Digests = make([]string, 0, len(references))
	for digest := range references {
		result.Digests = append(result.Digests, digest)
	}
	slices.Sort(result.Digests)
	return result, nil
}
