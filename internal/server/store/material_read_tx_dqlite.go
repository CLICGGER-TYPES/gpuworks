//go:build linux && dqlite

package store

import (
	"context"
	"database/sql"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// MaterialReadTx is one read-only snapshot of the replicated rows that name
// the data-class files every member of a control-plane cluster holds: the
// rows the wanted set is derived from (ADR 0148 decision 4). Its handle
// expires when the callback returns and must not be shared with another
// goroutine.
type MaterialReadTx struct {
	store *Store
}

// materialReadTimeout bounds one snapshot of the material rows.
const materialReadTimeout = 10 * time.Second

// WithMaterialReadTx reads the material rows in one read-only transaction:
// it does not take the database's writer, so it neither waits for nor
// delays a write.
func (s *Store) WithMaterialReadTx(ctx context.Context, fn func(*MaterialReadTx) error) error {
	ctx, cancel := context.WithTimeout(ctx, materialReadTimeout)
	defer cancel()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(&MaterialReadTx{store: &Store{db: tx, readDB: tx, storeState: s.storeState}})
	}, &sql.TxOptions{ReadOnly: true})
}

// OfflineImageBlobRows is Store.OfflineImageBlobRows in the snapshot.
func (t *MaterialReadTx) OfflineImageBlobRows(ctx context.Context) ([]Image, error) {
	return t.store.OfflineImageBlobRows(ctx)
}

// BenchmarkTokenizerRows is Store.BenchmarkTokenizerRows in the snapshot.
func (t *MaterialReadTx) BenchmarkTokenizerRows(ctx context.Context) ([]BenchmarkRun, error) {
	return t.store.BenchmarkTokenizerRows(ctx)
}

// BenchmarkDetailRows is Store.BenchmarkDetailRows in the snapshot.
func (t *MaterialReadTx) BenchmarkDetailRows(ctx context.Context) ([]BenchmarkPoint, error) {
	return t.store.BenchmarkDetailRows(ctx)
}

// ModelLogoRows is Store.ModelLogoRows in the snapshot.
func (t *MaterialReadTx) ModelLogoRows(ctx context.Context) ([]Model, error) {
	return t.store.ModelLogoRows(ctx)
}

// CompleteCatalogPackageReferences is Store.CompleteCatalogPackageReferences
// in the snapshot.
func (t *MaterialReadTx) CompleteCatalogPackageReferences(ctx context.Context) (CatalogPackageReferences, error) {
	return t.store.CompleteCatalogPackageReferences(ctx)
}

// BatchFileDigestsAcrossTenants is Store.BatchFileDigestsAcrossTenants in the
// snapshot.
func (t *MaterialReadTx) BatchFileDigestsAcrossTenants(ctx context.Context) ([]BatchFileDigest, error) {
	return t.store.BatchFileDigestsAcrossTenants(ctx)
}

// BatchResultSegmentRows is Store.BatchResultSegmentRows in the snapshot.
func (t *MaterialReadTx) BatchResultSegmentRows(ctx context.Context) ([]BatchResultSegment, error) {
	return t.store.BatchResultSegmentRows(ctx)
}

// CatalogOriginalRows is Store.CatalogOriginalRows in the snapshot.
func (t *MaterialReadTx) CatalogOriginalRows(ctx context.Context) ([]materialmodel.CatalogOriginalRow, error) {
	return t.store.CatalogOriginalRows(ctx)
}

// AdmittedMaterialManifests is Store.AdmittedMaterialManifests in the
// snapshot: the trust-root pointers a baseline reads with its wanted set
// (ADR 0148 decision 8).
func (t *MaterialReadTx) AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]MaterialManifestRecord, error) {
	return t.store.AdmittedMaterialManifests(ctx, clusterID)
}

// MaterialHoldersWithPrefix is Store.MaterialHoldersWithPrefix in the
// snapshot.
func (t *MaterialReadTx) MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]MaterialHolder, error) {
	return t.store.MaterialHoldersWithPrefix(ctx, prefix)
}

// MaterialTableCounts is Store.MaterialTableCounts in the snapshot.
func (t *MaterialReadTx) MaterialTableCounts(ctx context.Context) (MaterialTableCounts, error) {
	return t.store.MaterialTableCounts(ctx)
}

// OfflineImageBlobRowsSince is Store.OfflineImageBlobRowsSince in the snapshot.
func (t *MaterialReadTx) OfflineImageBlobRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialImageRow, MaterialTableWatermark, error) {
	return t.store.OfflineImageBlobRowsSince(ctx, wm)
}

// CatalogPackageRowsSince is Store.CatalogPackageRowsSince in the snapshot.
func (t *MaterialReadTx) CatalogPackageRowsSince(ctx context.Context, source CatalogPackageSource, wm MaterialTableWatermark) ([]MaterialCatalogPackageRow, MaterialTableWatermark, error) {
	return t.store.CatalogPackageRowsSince(ctx, source, wm)
}

// BenchmarkDetailRowsSince is Store.BenchmarkDetailRowsSince in the snapshot.
func (t *MaterialReadTx) BenchmarkDetailRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkPointRow, MaterialTableWatermark, error) {
	return t.store.BenchmarkDetailRowsSince(ctx, wm)
}

// ModelLogoRowsSince is Store.ModelLogoRowsSince in the snapshot.
func (t *MaterialReadTx) ModelLogoRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialModelLogoRow, MaterialTableWatermark, error) {
	return t.store.ModelLogoRowsSince(ctx, wm)
}

// BenchmarkTokenizerRowsSince is Store.BenchmarkTokenizerRowsSince in the
// snapshot.
func (t *MaterialReadTx) BenchmarkTokenizerRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkRunRow, MaterialTableWatermark, error) {
	return t.store.BenchmarkTokenizerRowsSince(ctx, wm)
}

// BatchFileRowsSince is Store.BatchFileRowsSince in the snapshot.
func (t *MaterialReadTx) BatchFileRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchFileRow, MaterialBatchWatermark, bool, error) {
	return t.store.BatchFileRowsSince(ctx, wm)
}

// BatchResultSegmentRowsSince is Store.BatchResultSegmentRowsSince in the
// snapshot.
func (t *MaterialReadTx) BatchResultSegmentRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchResultSegmentRow, MaterialBatchWatermark, bool, error) {
	return t.store.BatchResultSegmentRowsSince(ctx, wm)
}
