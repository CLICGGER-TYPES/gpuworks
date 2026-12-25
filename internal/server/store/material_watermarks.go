package store

import (
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// materialReadPageSize bounds one keyset-paginated read of material rows so a
// large cluster reads in bounded chunks over indexed keyset cursors instead of
// scanning whole tables in one query (ADR 0148 decision 4).
const materialReadPageSize = 500

// materialUpdatedAtLookback steps the incremental updated_at cursor back before
// the observed high-water timestamp so updates sharing the exact same timestamp
// (even for smaller primary keys) or written by a peer whose clock trails the
// writer of the high-water row are still caught without scanning the table.
const materialUpdatedAtLookback = 60 * time.Second

// MaterialTableWatermark records the highest primary key and stored update
// timestamp observed for one replicated table's material rows.
type MaterialTableWatermark = materialmodel.MaterialTableWatermark

// materialLookbackCursor computes the initial updated_at cursor text stepped
// back by materialUpdatedAtLookback while preserving the exact stored layout
// (space vs 'T', fractional seconds, and timezone suffix) so SQLite's TEXT
// comparison matches the partial (updated_at, id) index.
func materialLookbackCursor(stored string) string {
	if stored == "" {
		return ""
	}
	layouts := []string{
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		t, err := time.Parse(layout, stored)
		if err != nil {
			continue
		}
		outLayout := layout
		if strings.HasSuffix(stored, "Z") && strings.HasSuffix(layout, "-07:00") {
			continue
		}
		return t.Add(-materialUpdatedAtLookback).Format(outLayout)
	}
	return stored
}

type MaterialBatchWatermark = materialmodel.MaterialBatchWatermark
type CatalogPackageSource = materialmodel.CatalogPackageSource

const (
	CatalogSourceInferenceModel = materialmodel.CatalogSourceInferenceModel
	CatalogSourceInferenceSpec  = materialmodel.CatalogSourceInferenceSpec
	CatalogSourceDeployment     = materialmodel.CatalogSourceDeployment
	CatalogSourceInstance       = materialmodel.CatalogSourceInstance
	CatalogSourceCount          = materialmodel.CatalogSourceCount
)

type catalogPackageSourceSpec struct {
	kind         string
	table        string
	column       string
	crossTenants bool
}

var catalogPackageSourceSpecs = [CatalogSourceCount]catalogPackageSourceSpec{
	CatalogSourceInferenceModel: {kind: "inference model", table: "inference_models", column: "package_digest"},
	CatalogSourceInferenceSpec:  {kind: "inference spec", table: "inference_specs", column: "package_digest"},
	CatalogSourceDeployment:     {kind: "deployment", table: "deployments", column: "template_snapshot", crossTenants: true},
	CatalogSourceInstance:       {kind: "instance", table: "instances", column: "spec", crossTenants: true},
}

type MaterialTableCounts = materialmodel.MaterialTableCounts
type MaterialImageRow = materialmodel.MaterialImageRow
type MaterialCatalogPackageRow = materialmodel.MaterialCatalogPackageRow
type MaterialBenchmarkPointRow = materialmodel.MaterialBenchmarkPointRow
type MaterialModelLogoRow = materialmodel.ModelLogoRow
type MaterialBenchmarkRunRow = materialmodel.MaterialBenchmarkRunRow
type MaterialBatchFileRow = materialmodel.MaterialBatchFileRow
type MaterialBatchResultSegmentRow = materialmodel.MaterialBatchResultSegmentRow
