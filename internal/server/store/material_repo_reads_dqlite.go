//go:build linux && dqlite

package store

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

func imagesToModel(rows []Image) []materialmodel.ImageRow {
	out := make([]materialmodel.ImageRow, len(rows))
	for i, r := range rows {
		out[i] = materialmodel.ImageRow{
			ID:                r.ID,
			OfflineBlobPath:   r.OfflineBlobPath,
			OfflineBlobSHA256: r.OfflineBlobSHA256,
			OfflineBlobBytes:  r.OfflineBlobBytes,
		}
	}
	return out
}

func benchmarkRunsToModel(rows []BenchmarkRun) []materialmodel.BenchmarkRunRow {
	out := make([]materialmodel.BenchmarkRunRow, len(rows))
	for i, r := range rows {
		out[i] = materialmodel.BenchmarkRunRow{
			ID:           r.ID,
			LoadOrigin:   r.LoadOrigin,
			TokenizerRef: r.TokenizerRef,
		}
	}
	return out
}

func benchmarkPointsToModel(rows []BenchmarkPoint) []materialmodel.BenchmarkPointRow {
	out := make([]materialmodel.BenchmarkPointRow, len(rows))
	for i, r := range rows {
		out[i] = materialmodel.BenchmarkPointRow{
			ID:         r.ID,
			RunID:      r.RunID,
			Seq:        r.Seq,
			DetailPath: r.DetailPath,
		}
	}
	return out
}

func modelsToModel(rows []Model) []materialmodel.ModelRow {
	out := make([]materialmodel.ModelRow, len(rows))
	for i, r := range rows {
		out[i] = materialmodel.ModelRow{ID: r.ID, LogoPath: r.LogoPath}
	}
	return out
}

func batchResultSegmentsToModel(rows []BatchResultSegment) []materialmodel.BatchResultSegmentRow {
	out := make([]materialmodel.BatchResultSegmentRow, len(rows))
	for i, r := range rows {
		out[i] = materialmodel.BatchResultSegmentRow{
			BatchID: r.BatchID,
			Seq:     r.Seq,
			SHA256:  r.SHA256,
			Bytes:   r.Bytes,
		}
	}
	return out
}

// WrapMaterialReadTx adapts a *MaterialReadTx to materialmodel.ReadTx.
func WrapMaterialReadTx(tx *MaterialReadTx) materialmodel.ReadTx {
	if tx == nil {
		return nil
	}
	return &materialReadTxAdapter{tx: tx}
}

// ClusterIdentityToModel converts a store ClusterIdentity to materialmodel.
func ClusterIdentityToModel(in ClusterIdentity) materialmodel.ClusterIdentity {
	return clusterIdentityToModel(in)
}

// ManifestRecordToModel converts a store MaterialManifestRecord to materialmodel.
func ManifestRecordToModel(in MaterialManifestRecord) materialmodel.MaterialManifestRecord {
	return manifestRecordToModel(in)
}

// ManifestRecordFromModel converts a materialmodel MaterialManifestRecord to store.
func ManifestRecordFromModel(in materialmodel.MaterialManifestRecord) MaterialManifestRecord {
	return MaterialManifestRecord{
		SourceMemberID: in.SourceMemberID,
		ClusterID:      in.ClusterID,
		SourceKey:      in.SourceKey,
		Digest:         in.Digest,
		Bytes:          in.Bytes,
		RecordedAt:     in.RecordedAt,
	}
}

// ManifestRecordsToModel converts store MaterialManifestRecord rows to materialmodel.
func ManifestRecordsToModel(rows []MaterialManifestRecord) []materialmodel.MaterialManifestRecord {
	return manifestRecordsToModel(rows)
}

type materialReadTxAdapter struct {
	tx *MaterialReadTx
}

func (a *materialReadTxAdapter) OfflineImageBlobRows(ctx context.Context) ([]materialmodel.ImageRow, error) {
	rows, err := a.tx.OfflineImageBlobRows(ctx)
	return imagesToModel(rows), err
}

func (a *materialReadTxAdapter) BenchmarkTokenizerRows(ctx context.Context) ([]materialmodel.BenchmarkRunRow, error) {
	rows, err := a.tx.BenchmarkTokenizerRows(ctx)
	return benchmarkRunsToModel(rows), err
}

func (a *materialReadTxAdapter) BenchmarkDetailRows(ctx context.Context) ([]materialmodel.BenchmarkPointRow, error) {
	rows, err := a.tx.BenchmarkDetailRows(ctx)
	return benchmarkPointsToModel(rows), err
}

func (a *materialReadTxAdapter) ModelLogoRows(ctx context.Context) ([]materialmodel.ModelRow, error) {
	rows, err := a.tx.ModelLogoRows(ctx)
	return modelsToModel(rows), err
}

func (a *materialReadTxAdapter) CompleteCatalogPackageReferences(ctx context.Context) (materialmodel.CatalogPackageReferences, error) {
	return a.tx.CompleteCatalogPackageReferences(ctx)
}

func (a *materialReadTxAdapter) BatchFileDigestsAcrossTenants(ctx context.Context) ([]materialmodel.BatchFileDigest, error) {
	return a.tx.BatchFileDigestsAcrossTenants(ctx)
}

func (a *materialReadTxAdapter) BatchResultSegmentRows(ctx context.Context) ([]materialmodel.BatchResultSegmentRow, error) {
	rows, err := a.tx.BatchResultSegmentRows(ctx)
	return batchResultSegmentsToModel(rows), err
}

func (a *materialReadTxAdapter) CatalogOriginalRows(ctx context.Context) ([]materialmodel.CatalogOriginalRow, error) {
	return a.tx.CatalogOriginalRows(ctx)
}

func (a *materialReadTxAdapter) AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]materialmodel.MaterialManifestRecord, error) {
	rows, err := a.tx.AdmittedMaterialManifests(ctx, clusterID)
	return manifestRecordsToModel(rows), err
}

func (a *materialReadTxAdapter) MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]materialmodel.MaterialHolder, error) {
	return a.tx.MaterialHoldersWithPrefix(ctx, prefix)
}

func (a *materialReadTxAdapter) MaterialTableCounts(ctx context.Context) (materialmodel.MaterialTableCounts, error) {
	return a.tx.MaterialTableCounts(ctx)
}

func (a *materialReadTxAdapter) OfflineImageBlobRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialImageRow, materialmodel.MaterialTableWatermark, error) {
	return a.tx.OfflineImageBlobRowsSince(ctx, wm)
}

func (a *materialReadTxAdapter) CatalogPackageRowsSince(ctx context.Context, source materialmodel.CatalogPackageSource, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialCatalogPackageRow, materialmodel.MaterialTableWatermark, error) {
	return a.tx.CatalogPackageRowsSince(ctx, source, wm)
}

func (a *materialReadTxAdapter) BenchmarkDetailRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkPointRow, materialmodel.MaterialTableWatermark, error) {
	return a.tx.BenchmarkDetailRowsSince(ctx, wm)
}

func (a *materialReadTxAdapter) ModelLogoRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.ModelLogoRow, materialmodel.MaterialTableWatermark, error) {
	return a.tx.ModelLogoRowsSince(ctx, wm)
}

func (a *materialReadTxAdapter) BenchmarkTokenizerRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkRunRow, materialmodel.MaterialTableWatermark, error) {
	return a.tx.BenchmarkTokenizerRowsSince(ctx, wm)
}

func (a *materialReadTxAdapter) BatchFileRowsSince(ctx context.Context, wm materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchFileRow, materialmodel.MaterialBatchWatermark, bool, error) {
	return a.tx.BatchFileRowsSince(ctx, wm)
}

func (a *materialReadTxAdapter) BatchResultSegmentRowsSince(ctx context.Context, wm materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchResultSegmentRow, materialmodel.MaterialBatchWatermark, bool, error) {
	return a.tx.BatchResultSegmentRowsSince(ctx, wm)
}

func (r *MaterialRepo) WithMaterialReadTx(ctx context.Context, fn func(materialmodel.ReadTx) error) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.WithMaterialReadTx(ctx, func(tx *MaterialReadTx) error {
		return fn(&materialReadTxAdapter{tx: tx})
	})
}

func (r *MaterialRepo) OfflineImageBlobRows(ctx context.Context) ([]materialmodel.ImageRow, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.OfflineImageBlobRows(ctx)
	return imagesToModel(rows), err
}

func (r *MaterialRepo) BenchmarkTokenizerRows(ctx context.Context) ([]materialmodel.BenchmarkRunRow, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.BenchmarkTokenizerRows(ctx)
	return benchmarkRunsToModel(rows), err
}

func (r *MaterialRepo) BenchmarkDetailRows(ctx context.Context) ([]materialmodel.BenchmarkPointRow, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.BenchmarkDetailRows(ctx)
	return benchmarkPointsToModel(rows), err
}

func (r *MaterialRepo) ModelLogoRows(ctx context.Context) ([]materialmodel.ModelRow, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.ModelLogoRows(ctx)
	return modelsToModel(rows), err
}

func (r *MaterialRepo) CompleteCatalogPackageReferences(ctx context.Context) (materialmodel.CatalogPackageReferences, error) {
	if r == nil || r.st == nil {
		return materialmodel.CatalogPackageReferences{}, errNilMaterialStore
	}
	return r.st.CompleteCatalogPackageReferences(ctx)
}

func (r *MaterialRepo) BatchFileDigestsAcrossTenants(ctx context.Context) ([]materialmodel.BatchFileDigest, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	return r.st.BatchFileDigestsAcrossTenants(ctx)
}

func (r *MaterialRepo) CatalogOriginalRows(ctx context.Context) ([]materialmodel.CatalogOriginalRow, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	return r.st.CatalogOriginalRows(ctx)
}

func (r *MaterialRepo) BatchResultSegmentRows(ctx context.Context) ([]materialmodel.BatchResultSegmentRow, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.BatchResultSegmentRows(ctx)
	return batchResultSegmentsToModel(rows), err
}

func (r *MaterialRepo) AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]materialmodel.MaterialManifestRecord, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.AdmittedMaterialManifests(ctx, clusterID)
	return manifestRecordsToModel(rows), err
}

func (r *MaterialRepo) ClusterMaterialManifests(ctx context.Context, clusterID string) ([]materialmodel.MaterialManifestRecord, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.ClusterMaterialManifests(ctx, clusterID)
	return manifestRecordsToModel(rows), err
}

func (r *MaterialRepo) MaterialTableCounts(ctx context.Context) (materialmodel.MaterialTableCounts, error) {
	if r == nil || r.st == nil {
		return materialmodel.MaterialTableCounts{}, errNilMaterialStore
	}
	return r.st.MaterialTableCounts(ctx)
}

func (r *MaterialRepo) OfflineImageBlobRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialImageRow, materialmodel.MaterialTableWatermark, error) {
	if r == nil || r.st == nil {
		return nil, materialmodel.MaterialTableWatermark{}, errNilMaterialStore
	}
	return r.st.OfflineImageBlobRowsSince(ctx, wm)
}

func (r *MaterialRepo) CatalogPackageRowsSince(ctx context.Context, source materialmodel.CatalogPackageSource, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialCatalogPackageRow, materialmodel.MaterialTableWatermark, error) {
	if r == nil || r.st == nil {
		return nil, materialmodel.MaterialTableWatermark{}, errNilMaterialStore
	}
	return r.st.CatalogPackageRowsSince(ctx, source, wm)
}

func (r *MaterialRepo) BenchmarkDetailRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkPointRow, materialmodel.MaterialTableWatermark, error) {
	if r == nil || r.st == nil {
		return nil, materialmodel.MaterialTableWatermark{}, errNilMaterialStore
	}
	return r.st.BenchmarkDetailRowsSince(ctx, wm)
}

func (r *MaterialRepo) ModelLogoRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.ModelLogoRow, materialmodel.MaterialTableWatermark, error) {
	if r == nil || r.st == nil {
		return nil, materialmodel.MaterialTableWatermark{}, errNilMaterialStore
	}
	return r.st.ModelLogoRowsSince(ctx, wm)
}

func (r *MaterialRepo) BenchmarkTokenizerRowsSince(ctx context.Context, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkRunRow, materialmodel.MaterialTableWatermark, error) {
	if r == nil || r.st == nil {
		return nil, materialmodel.MaterialTableWatermark{}, errNilMaterialStore
	}
	return r.st.BenchmarkTokenizerRowsSince(ctx, wm)
}

func (r *MaterialRepo) BatchFileRowsSince(ctx context.Context, wm materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchFileRow, materialmodel.MaterialBatchWatermark, bool, error) {
	if r == nil || r.st == nil {
		return nil, materialmodel.MaterialBatchWatermark{}, false, errNilMaterialStore
	}
	return r.st.BatchFileRowsSince(ctx, wm)
}

func (r *MaterialRepo) BatchResultSegmentRowsSince(ctx context.Context, wm materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchResultSegmentRow, materialmodel.MaterialBatchWatermark, bool, error) {
	if r == nil || r.st == nil {
		return nil, materialmodel.MaterialBatchWatermark{}, false, errNilMaterialStore
	}
	return r.st.BatchResultSegmentRowsSince(ctx, wm)
}
