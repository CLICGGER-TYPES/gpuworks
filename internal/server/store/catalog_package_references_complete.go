//go:build linux && dqlite

package store

import (
	"context"
	"slices"
)

// CatalogPackageReferences is every catalog package a cluster member must
// hold, read from one bounded database snapshot, and the rows whose
// reference cannot be read.
type CatalogPackageReferences struct {
	// Digests lists the packages, lowercase, sorted, without repeats.
	Digests []string
	// Unreadable lists the rows whose package reference is not valid JSON
	// or not a SHA-256, in the order of the four tables, then by id. Such a
	// row is the same on every member: the material code skips it and
	// reports it, it closes no member (ADR 0095 decision 12). None of its
	// digests is in Digests, not even a valid one beside the bad one.
	Unreadable []CatalogPackageReferenceRow
}

// CatalogPackageReferenceRow names one row by its kind ("inference model",
// "inference spec", "deployment" or "instance") and id; never by its value.
type CatalogPackageReferenceRow struct {
	Kind string
	ID   uint
}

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
