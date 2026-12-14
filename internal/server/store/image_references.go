package store

import (
	"encoding/json"
	"log/slog"
	"sort"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/pullref"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// imageReferenceBatch bounds one IN list. SQLite allows 32766 parameters; a
// fixed, much smaller batch keeps every statement cheap and the plan stable.
const imageReferenceBatch = 500

// ImageReferenceCounts counts, per image ref, the deployments that name it,
// the instances not yet finished with it, and the models bound to its catalog
// row. Refs with no reference are absent from the map.
func (s *Store) ImageReferenceCounts(refs []string) (map[string]int, error) {
	return imageReferenceCounts(s.db, refs)
}

// ImageReferenceCounts is Store.ImageReferenceCounts for a caller of the
// tenant: the tenant's own deployments and unfinished instances that name
// each ref, and the models bound to its catalog row, which are the
// platform's catalog and the same for every tenant. Another tenant's
// deployments and instances are not counted, so the count a tenant reads
// tells it nothing about the others (ADR 0099 decision 6).
func (t *TenantStore) ImageReferenceCounts(refs []string) (map[string]int, error) {
	return referenceTotals(imageReferenceKindsIn(t.imageReferenceScope(), refs))
}

// imageReferenceScope is the tenant's deployments and instances and the
// platform's models.
func (t *TenantStore) imageReferenceScope() imageReferenceScope {
	return imageReferenceScope{
		deployments: func() *gorm.DB { return t.deployments(t.reader()) },
		instances:   func() *gorm.DB { return t.instances(t.reader()) },
		models:      func() *gorm.DB { return t.reader().Table("models") },
	}
}

func imageReferenceCounts(db *gorm.DB, refs []string) (map[string]int, error) {
	return referenceTotals(imageReferenceKinds(db, refs))
}

// referenceTotals is the sum of each ref's references by kind.
func referenceTotals(kinds map[string]imageReferences, err error) (map[string]int, error) {
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(kinds))
	for ref, k := range kinds {
		out[ref] = k.Deployments + k.Instances + k.Models
	}
	return out, nil
}

// imageReferences are an image ref's references by kind.
type imageReferences struct{ Deployments, Instances, Models int }

// imageReferenceScope is where the three counts read: the deployments, the
// instances and the models tables, each a fresh query.
type imageReferenceScope struct {
	deployments, instances, models func() *gorm.DB
}

// imageReferenceKinds is imageReferenceCounts by kind, over every tenant: the
// same three grouped queries per batch of refs.
func imageReferenceKinds(db *gorm.DB, refs []string) (map[string]imageReferences, error) {
	return imageReferenceKindsIn(platformImageReferenceScope(db), refs)
}

// platformImageReferenceScope is every tenant's deployments and instances
// and the models.
func platformImageReferenceScope(db *gorm.DB) imageReferenceScope {
	return imageReferenceScope{
		deployments: func() *gorm.DB { return acrossTenants(db).db.Table("deployments") },
		instances:   func() *gorm.DB { return acrossTenants(db).db.Table("instances") },
		models:      func() *gorm.DB { return acrossTenants(db).db.Table("models") },
	}
}

// imageReferenceQueries are the grouped counts of batch in scope, one per
// kind: deployments, unfinished instances, models.
func imageReferenceQueries(scope imageReferenceScope, batch []string) []*gorm.DB {
	return []*gorm.DB{
		scope.deployments().Select("image AS ref, COUNT(*) AS n").Where("image IN ?", batch).Group("image"),
		scope.instances().Select("image AS ref, COUNT(*) AS n").
			Where("image IN ? AND state NOT IN ?", batch, proto.InstanceFinishedStates()).Group("image"),
		scope.models().Select("image_versions.image_ref AS ref, COUNT(*) AS n").
			Joins("JOIN image_versions ON image_versions.id = models.image_id").
			Where("image_versions.image_ref IN ?", batch).Group("image_versions.image_ref"),
	}
}

// imageReferenceKindsIn counts refs by kind in scope.
func imageReferenceKindsIn(scope imageReferenceScope, refs []string) (map[string]imageReferences, error) {
	out := map[string]imageReferences{}
	type refCount struct {
		Ref   string `gorm:"column:ref"`
		Count int    `gorm:"column:n"`
	}
	for start := 0; start < len(refs); start += imageReferenceBatch {
		batch := refs[start:min(start+imageReferenceBatch, len(refs))]
		for kind, query := range imageReferenceQueries(scope, batch) {
			var rows []refCount
			if err := query.Scan(&rows).Error; err != nil {
				return nil, err
			}
			for _, row := range rows {
				k := out[row.Ref]
				switch kind {
				case 0:
					k.Deployments += row.Count
				case 1:
					k.Instances += row.Count
				default:
					k.Models += row.Count
				}
				out[row.Ref] = k
			}
		}
	}
	return out, nil
}

// ReconcileMissingOfficialImages applies the catalog's removal rule to the
// system rows a manifest no longer lists (every official row whose ref is not
// in seen): a row nothing references and no node holds is deleted together
// with its node presence rows and, when it was the last one, its series; a
// referenced row, or one some node holds, is kept as an older version
// (deprecated) so the deployments using it keep working and an image a node
// already pulled stays visible until it is removed there. The writes are one
// transaction.
func (s *Store) ReconcileMissingOfficialImages(seen map[string]struct{}, since string) (deleted, deprecated int, err error) {
	// System rows are bounded by the manifest size, so reading them all and
	// taking the difference in memory beats a NOT IN over every seen ref.
	var official []Image
	if err := s.db.Select("id", "image_ref", "series_id", "deprecated", "deprecated_since", "auto_select", "registry_sources", "vllm_omni", "registry_digest").Where("source = ?", "official").Find(&official).Error; err != nil {
		return 0, 0, err
	}
	missing := make([]Image, 0, len(official))
	refs := make([]string, 0, len(official))
	for _, row := range official {
		if _, ok := seen[row.ImageRef]; ok {
			continue
		}
		missing = append(missing, row)
		refs = append(refs, row.ImageRef)
	}
	if len(missing) == 0 {
		return 0, 0, nil
	}
	counts, err := s.ImageReferenceCounts(refs)
	if err != nil {
		return 0, 0, err
	}
	held, err := imageVersionsPresentOnNodes(s.db, missing)
	if err != nil {
		return 0, 0, err
	}
	// Installed template packages update independently of the image catalog.
	// Keep the row and its other mirrors while a spec names the canonical
	// reference or one of those mirrors. Read this set once per reconciliation.
	var templateRefs []struct{ Image, Source string }
	if err := s.db.Model(&InferenceSpecRow{}).Distinct("image", "source").Scan(&templateRefs).Error; err != nil {
		return 0, 0, err
	}
	// Upstream template packages can still require a withdrawn release in the
	// picker. A user template retains its sources for explicit use, following
	// the same deprecation rule as a deployment that already uses the image.
	upstreamPins := map[string]bool{}
	userPins := map[string]bool{}
	for _, spec := range templateRefs {
		key := pullref.RefKey(spec.Image)
		if spec.Source == "upstream" {
			upstreamPins[key] = true
		} else {
			userPins[key] = true
		}
	}
	var retained []uint
	var retainedRefs []string
	var deprecateIDs, deleteIDs, withdrawnEvidence []uint
	var deprecatedRefs, deletedRefs []string
	seriesIDs := map[uint]struct{}{}
	for _, row := range missing {
		if row.VLLMOmni != nil || row.RegistryDigest != "" {
			withdrawnEvidence = append(withdrawnEvidence, row.ID)
		}
		var mirrors []string
		if row.RegistrySources != "" {
			if err := json.Unmarshal([]byte(row.RegistrySources), &mirrors); err != nil {
				slog.Warn("skipping missing official image with invalid registry_sources", "image_id", row.ID, "error", err)
				continue
			}
		}
		key := pullref.RefKey(row.ImageRef)
		upstream, user := upstreamPins[key], userPins[key]
		for _, ref := range mirrors {
			if pullref.IsArchiveURL(ref) {
				continue
			}
			k := pullref.RefKey(ref)
			upstream = upstream || upstreamPins[k]
			user = user || userPins[k]
		}
		if upstream {
			if row.AutoSelect != "manual" {
				retained = append(retained, row.ID)
				retainedRefs = append(retainedRefs, row.ImageRef)
			}
			continue
		}
		if user || counts[row.ImageRef] > 0 || held[row.ID] {
			// Already deprecated by an earlier catalog: keep the version that
			// first dropped it.
			if row.Deprecated && row.DeprecatedSince != "" {
				continue
			}
			deprecateIDs = append(deprecateIDs, row.ID)
			deprecatedRefs = append(deprecatedRefs, row.ImageRef)
			continue
		}
		deleteIDs = append(deleteIDs, row.ID)
		deletedRefs = append(deletedRefs, row.ImageRef)
		seriesIDs[row.SeriesID] = struct{}{}
	}
	affectedSeries := make([]uint, 0, len(seriesIDs))
	for id := range seriesIDs {
		affectedSeries = append(affectedSeries, id)
	}
	sort.Slice(affectedSeries, func(i, j int) bool { return affectedSeries[i] < affectedSeries[j] })
	var deletedSeries []string
	err = s.db.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(retained); start += imageReferenceBatch {
			if err := tx.Model(&Image{}).Where("id IN ?", retained[start:min(start+imageReferenceBatch, len(retained))]).Update("auto_select", "manual").Error; err != nil {
				return err
			}
		}
		for start := 0; start < len(deprecateIDs); start += imageReferenceBatch {
			batch := deprecateIDs[start:min(start+imageReferenceBatch, len(deprecateIDs))]
			if err := tx.Model(&Image{}).Where("id IN ?", batch).Updates(map[string]any{"deprecated": true, "deprecated_since": since}).Error; err != nil {
				return err
			}
		}
		for start := 0; start < len(deleteIDs); start += imageReferenceBatch {
			batch := deleteIDs[start:min(start+imageReferenceBatch, len(deleteIDs))]
			if err := tx.Where("image_version_id IN ?", batch).Delete(&ImageNode{}).Error; err != nil {
				return err
			}
			if err := tx.Where("id IN ?", batch).Delete(&Image{}).Error; err != nil {
				return err
			}
		}
		// Withdrawn releases may still be resolvable by tag for existing users.
		// Their Omni evidence belongs to the previous catalog.
		for start := 0; start < len(withdrawnEvidence); start += imageReferenceBatch {
			batch := withdrawnEvidence[start:min(start+imageReferenceBatch, len(withdrawnEvidence))]
			if err := tx.Model(&Image{}).Where("id IN ?", batch).Updates(map[string]any{"vllm_omni": nil, "registry_digest": ""}).Error; err != nil {
				return err
			}
		}
		if len(affectedSeries) == 0 {
			return nil
		}
		empty := tx.Model(&ImageSeries{}).
			Where("source = ? AND id IN ?", "official", affectedSeries).
			Where("NOT EXISTS (SELECT 1 FROM image_versions WHERE image_versions.series_id = image_series.id)")
		if err := empty.Pluck("name", &deletedSeries).Error; err != nil {
			return err
		}
		if len(deletedSeries) == 0 {
			return nil
		}
		return tx.Where("source = ? AND name IN ?", "official", deletedSeries).Delete(&ImageSeries{}).Error
	})
	if err != nil {
		return 0, 0, err
	}
	for _, ref := range deletedRefs {
		s.Bus.PublishChange("image", ref, "deleted")
	}
	for _, name := range deletedSeries {
		s.Bus.PublishChange("image", name, "series_deleted")
	}
	for _, ref := range append(deprecatedRefs, retainedRefs...) {
		s.Bus.PublishChange("image", ref, "updated")
	}
	return len(deleteIDs), len(deprecateIDs), nil
}

// imageVersionsPresentOnNodes reports which of rows some node holds (an image
// node row in state present). It only keeps a row the catalog dropped; it is
// not a reference for deletion, which a node holding the image never blocks.
func imageVersionsPresentOnNodes(db *gorm.DB, rows []Image) (map[uint]bool, error) {
	out := map[uint]bool{}
	for start := 0; start < len(rows); start += imageReferenceBatch {
		batch := rows[start:min(start+imageReferenceBatch, len(rows))]
		ids := make([]uint, 0, len(batch))
		for _, row := range batch {
			ids = append(ids, row.ID)
		}
		var held []uint
		if err := db.Model(&ImageNode{}).Distinct("image_version_id").
			Where("image_version_id IN ? AND state = ?", ids, ImageStatePresent).Pluck("image_version_id", &held).Error; err != nil {
			return nil, err
		}
		for _, id := range held {
			out[id] = true
		}
	}
	return out, nil
}

// imageInUse is IMAGE_IN_USE for the references of one or more image refs,
// summed by kind; nil when there are none.
func imageInUse(kinds map[string]imageReferences) *InUseError {
	var sum imageReferences
	for _, k := range kinds {
		sum.Deployments += k.Deployments
		sum.Instances += k.Instances
		sum.Models += k.Models
	}
	if sum == (imageReferences{}) {
		return nil
	}
	return &InUseError{Code: messages.ErrorImageInUse, Referrers: []ReferrerGroup{
		{Kind: "deployment", Count: sum.Deployments}, {Kind: "instance", Count: sum.Instances}, {Kind: "model", Count: sum.Models},
	}, Fallback: "The image is still referenced by a deployment, an unfinished instance, or a model. Delete those references first.", Err: ErrReferenced}
}
