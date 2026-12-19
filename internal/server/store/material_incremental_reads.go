package store

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"gorm.io/gorm"
)

// hasBatchFileSHA256Column reports whether batch_files carries the sha256
// column (migration 312). Pre-upgrade backups inspect a database snapshot
// taken before migration 312 runs, where no batch file digests are recorded
// yet. Once observed present on a Store, the result is latched in memory so
// live serving reads pay no extra schema query.
//
// compat: until v26.12 pre-migration-312 cluster snapshots lack batch_files.sha256
func (s *Store) hasBatchFileSHA256Column(ctx context.Context, db *gorm.DB) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.storeState != nil && s.storeState.hasBatchFileSHA256.Load() {
		return true, nil
	}
	present, err := tableHasColumn(db, "batch_files", "sha256")
	if err != nil {
		return false, err
	}
	if present && s.storeState != nil {
		s.storeState.hasBatchFileSHA256.Store(true)
	}
	return present, nil
}

// hasBatchResultSegmentsTable reports whether batch_result_segments exists
// (migration 326). Pre-upgrade backups inspect a database snapshot taken
// before migration 326 runs, where no replicated partial-result segments
// exist. Once observed present on a Store, the result is latched in memory so
// live serving reads pay no extra schema query.
//
// compat: until v26.12 pre-migration-326 cluster snapshots lack batch_result_segments
func (s *Store) hasBatchResultSegmentsTable(ctx context.Context, db *gorm.DB) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.storeState != nil && s.storeState.hasBatchResultSegments.Load() {
		return true, nil
	}
	var n int64
	if err := db.Raw("SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = ?", "batch_result_segments").Scan(&n).Error; err != nil {
		return false, err
	}
	present := n > 0
	if present && s.storeState != nil {
		s.storeState.hasBatchResultSegments.Store(true)
	}
	return present, nil
}

// MaterialTableCounts counts the non-empty material reference rows in each
// replicated table using the partial/covering indexes.
func (s *Store) MaterialTableCounts(ctx context.Context) (MaterialTableCounts, error) {
	var counts MaterialTableCounts
	count := func(table, column string, crossTenant bool) (int64, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		db := s.reader().WithContext(ctx)
		if crossTenant {
			db = acrossTenants(db).db
		}
		var n int64
		q := "SELECT COUNT(*) FROM " + table + " WHERE " + column + " <> ''"
		if err := db.Raw(q).Scan(&n).Error; err != nil {
			return 0, err
		}
		return n, nil
	}
	var err error
	if counts.Images, err = count("image_versions", "offline_blob_path", false); err != nil {
		return MaterialTableCounts{}, err
	}
	for src, spec := range catalogPackageSourceSpecs {
		if counts.CatalogPackages[src], err = count(spec.table, spec.column, spec.crossTenants); err != nil {
			return MaterialTableCounts{}, err
		}
	}
	if counts.Details, err = count("benchmark_points", "detail_path", true); err != nil {
		return MaterialTableCounts{}, err
	}
	if counts.Logos, err = count("models", "logo_path", false); err != nil {
		return MaterialTableCounts{}, err
	}
	if counts.Tokenizers, err = count("benchmark_runs", "tokenizer_ref", true); err != nil {
		return MaterialTableCounts{}, err
	}
	hasBatchSHA256, err := s.hasBatchFileSHA256Column(ctx, acrossTenants(s.reader().WithContext(ctx)).db)
	if err != nil {
		return MaterialTableCounts{}, err
	}
	if hasBatchSHA256 {
		if counts.BatchFiles, err = count("batch_files", "sha256", true); err != nil {
			return MaterialTableCounts{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return MaterialTableCounts{}, err
	}
	if err := acrossTenants(s.reader().WithContext(ctx)).db.Raw("SELECT COUNT(*) FROM batch_files").Scan(&counts.BatchFilesTotal).Error; err != nil {
		return MaterialTableCounts{}, err
	}
	hasSegments, err := s.hasBatchResultSegmentsTable(ctx, acrossTenants(s.reader().WithContext(ctx)).db)
	if err != nil {
		return MaterialTableCounts{}, err
	}
	if hasSegments {
		if err := acrossTenants(s.reader().WithContext(ctx)).db.Raw("SELECT COUNT(*) FROM batch_result_segments").Scan(&counts.BatchResultSegments).Error; err != nil {
			return MaterialTableCounts{}, err
		}
	}
	return counts, nil
}

// pageMaterialByIDAndUpdated reads either all non-empty rows of table (when
// wm.zero() is true) or only rows inserted (id > wm.MaxID) or updated since
// wm.MaxUpdatedAt minus materialUpdatedAtLookback, using indexed keyset
// pagination of materialReadPageSize rows per query.
func pageMaterialByIDAndUpdated[T any](
	ctx context.Context,
	db *gorm.DB,
	selectCols, table, filterCol string,
	wm MaterialTableWatermark,
	keyOf func(T) (uint, string),
) ([]T, MaterialTableWatermark, error) {
	nextWM := wm
	if wm.zero() {
		var out []T
		var afterID uint
		q := "SELECT " + selectCols + ", COALESCE(CAST(updated_at AS TEXT), '') AS updated_text FROM " + table +
			" WHERE " + filterCol + " <> '' AND id > ? ORDER BY id LIMIT ?"
		for {
			if err := ctx.Err(); err != nil {
				return nil, MaterialTableWatermark{}, err
			}
			var page []T
			if err := db.Raw(q, afterID, materialReadPageSize).Scan(&page).Error; err != nil {
				return nil, MaterialTableWatermark{}, err
			}
			for _, row := range page {
				id, updated := keyOf(row)
				nextWM.observe(id, updated)
				afterID = id
			}
			out = append(out, page...)
			if len(page) < materialReadPageSize {
				break
			}
		}
		return out, nextWM, nil
	}

	// Incremental read: merge newly inserted rows (id > wm.MaxID) and rows
	// updated within or after the clock-skew lookback window, deduplicating by id.
	byID := map[uint]T{}
	var order []uint
	record := func(row T) (uint, string) {
		id, updated := keyOf(row)
		nextWM.observe(id, updated)
		if _, exists := byID[id]; !exists {
			order = append(order, id)
		}
		byID[id] = row
		return id, updated
	}

	// 1. Newly inserted rows by primary key (catches inserts even with skewed clocks).
	afterID := wm.MaxID
	qByID := "SELECT " + selectCols + ", COALESCE(CAST(updated_at AS TEXT), '') AS updated_text FROM " + table +
		" WHERE " + filterCol + " <> '' AND id > ? ORDER BY id LIMIT ?"
	for {
		if err := ctx.Err(); err != nil {
			return nil, MaterialTableWatermark{}, err
		}
		var page []T
		if err := db.Raw(qByID, afterID, materialReadPageSize).Scan(&page).Error; err != nil {
			return nil, MaterialTableWatermark{}, err
		}
		for _, row := range page {
			id, _ := record(row)
			afterID = id
		}
		if len(page) < materialReadPageSize {
			break
		}
	}

	// 2. Updated rows by (updated_at, id) keyset cursor stepped back by
	// materialUpdatedAtLookback with id=0 so same-timestamp ties and lagging
	// cluster clocks are caught while still using the partial updated_at index.
	afterUpdated, afterUpdatedID := materialLookbackCursor(wm.MaxUpdatedAt), uint(0)
	qByUpdated := "SELECT " + selectCols + ", COALESCE(CAST(updated_at AS TEXT), '') AS updated_text FROM " + table +
		" WHERE " + filterCol + " <> '' AND (updated_at, id) > (?, ?) ORDER BY updated_at, id LIMIT ?"
	for {
		if err := ctx.Err(); err != nil {
			return nil, MaterialTableWatermark{}, err
		}
		var page []T
		if err := db.Raw(qByUpdated, afterUpdated, afterUpdatedID, materialReadPageSize).Scan(&page).Error; err != nil {
			return nil, MaterialTableWatermark{}, err
		}
		for _, row := range page {
			id, updated := record(row)
			afterUpdated, afterUpdatedID = updated, id
		}
		if len(page) < materialReadPageSize {
			break
		}
	}

	out := make([]T, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out, nextWM, nil
}

// OfflineImageBlobRowsSince returns offline-blob image rows added or updated
// since wm, or all of them when wm is zero, using indexed keyset pagination.
func (s *Store) OfflineImageBlobRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialImageRow, MaterialTableWatermark, error) {
	return pageMaterialByIDAndUpdated(
		ctx, s.reader().WithContext(ctx),
		"id, offline_blob_path, offline_blob_sha256, offline_blob_bytes",
		"image_versions", "offline_blob_path", wm,
		func(r MaterialImageRow) (uint, string) { return r.ID, r.UpdatedText },
	)
}

// CatalogPackageRowsSince returns parsed catalog package reference rows for
// source added or updated since wm, or all of them when wm is zero, using
// indexed keyset pagination.
func (s *Store) CatalogPackageRowsSince(ctx context.Context, source CatalogPackageSource, wm MaterialTableWatermark) ([]MaterialCatalogPackageRow, MaterialTableWatermark, error) {
	if source < 0 || source >= CatalogSourceCount {
		return nil, MaterialTableWatermark{}, fmt.Errorf("unknown catalog package source %d", source)
	}
	spec := catalogPackageSourceSpecs[source]
	db := s.reader().WithContext(ctx)
	if spec.crossTenants {
		db = acrossTenants(db).db
	}
	type rawRow struct {
		ID          uint
		Value       string
		UpdatedText string
	}
	rawRows, nextWM, err := pageMaterialByIDAndUpdated(
		ctx, db,
		"id, "+spec.column+" AS value",
		spec.table, spec.column, wm,
		func(r rawRow) (uint, string) { return r.ID, r.UpdatedText },
	)
	if err != nil {
		return nil, MaterialTableWatermark{}, fmt.Errorf("read %s package reference inventory: %w", spec.kind, err)
	}
	out := make([]MaterialCatalogPackageRow, 0, len(rawRows))
	for _, r := range rawRows {
		own := map[string]struct{}{}
		if err := addCompleteCatalogPackageReference(own, spec.kind, r.ID, r.Value); err != nil {
			out = append(out, MaterialCatalogPackageRow{ID: r.ID, Kind: spec.kind, Unreadable: true, UpdatedText: r.UpdatedText})
			continue
		}
		digests := slices.Sorted(maps.Keys(own))
		out = append(out, MaterialCatalogPackageRow{ID: r.ID, Kind: spec.kind, Digests: digests, UpdatedText: r.UpdatedText})
	}
	return out, nextWM, nil
}

// BenchmarkDetailRowsSince returns benchmark detail rows of every tenant added
// or updated since wm, or all of them when wm is zero, using indexed keyset
// pagination.
func (s *Store) BenchmarkDetailRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkPointRow, MaterialTableWatermark, error) {
	return pageMaterialByIDAndUpdated(
		ctx, acrossTenants(s.reader().WithContext(ctx)).db,
		"id, run_id, seq, detail_path",
		"benchmark_points", "detail_path", wm,
		func(r MaterialBenchmarkPointRow) (uint, string) { return r.ID, r.UpdatedText },
	)
}

// ModelLogoRowsSince returns model logo rows added or updated since wm, or all
// of them when wm is zero, using indexed keyset pagination.
func (s *Store) ModelLogoRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialModelLogoRow, MaterialTableWatermark, error) {
	return pageMaterialByIDAndUpdated(
		ctx, s.reader().WithContext(ctx),
		"id, logo_path",
		"models", "logo_path", wm,
		func(r MaterialModelLogoRow) (uint, string) { return r.ID, r.UpdatedText },
	)
}

// BenchmarkTokenizerRowsSince returns benchmark tokenizer rows of every tenant
// added or updated since wm, or all of them when wm is zero, using indexed
// keyset pagination.
func (s *Store) BenchmarkTokenizerRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkRunRow, MaterialTableWatermark, error) {
	return pageMaterialByIDAndUpdated(
		ctx, acrossTenants(s.reader().WithContext(ctx)).db,
		"id, load_origin, tokenizer_ref",
		"benchmark_runs", "tokenizer_ref", wm,
		func(r MaterialBenchmarkRunRow) (uint, string) { return r.ID, r.UpdatedText },
	)
}

// BatchFileRowsSince returns batch file digest rows of every tenant inserted
// after wm.MaxRowID, or all of them (keyset-paginated by id) when wm.MaxRowID
// is zero or the anchor row at wm.MaxRowID was deleted or modified (SQLite
// rowid reuse protection). The bool reports whether a full table read was
// performed so callers replace rather than merge cached rows.
func (s *Store) BatchFileRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchFileRow, MaterialBatchWatermark, bool, error) {
	hasSHA256, err := s.hasBatchFileSHA256Column(ctx, acrossTenants(s.reader().WithContext(ctx)).db)
	if err != nil {
		return nil, MaterialBatchWatermark{}, false, err
	}
	if !hasSHA256 {
		return nil, MaterialBatchWatermark{}, true, nil
	}
	db := acrossTenants(s.reader().WithContext(ctx)).db
	needFull := wm.MaxRowID == 0
	if !needFull {
		if err := ctx.Err(); err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		var anchor []struct {
			ID     string
			SHA256 string
		}
		if err := db.Raw("SELECT id, sha256 FROM batch_files WHERE rowid = ?", wm.MaxRowID).Scan(&anchor).Error; err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		if len(anchor) != 1 || anchor[0].ID != wm.AnchorID || anchor[0].SHA256 != wm.AnchorSHA256 {
			needFull = true
		}
	}

	if needFull {
		var nextWM MaterialBatchWatermark
		var out []MaterialBatchFileRow
		hasCursor := false
		var afterID string
		for {
			if err := ctx.Err(); err != nil {
				return nil, MaterialBatchWatermark{}, false, err
			}
			var page []MaterialBatchFileRow
			var err error
			if !hasCursor {
				err = db.Raw("SELECT rowid AS row_id, id, sha256, bytes FROM batch_files WHERE sha256 <> '' ORDER BY id LIMIT ?", materialReadPageSize).Scan(&page).Error
			} else {
				err = db.Raw("SELECT rowid AS row_id, id, sha256, bytes FROM batch_files WHERE sha256 <> '' AND id > ? ORDER BY id LIMIT ?", afterID, materialReadPageSize).Scan(&page).Error
			}
			if err != nil {
				return nil, MaterialBatchWatermark{}, false, err
			}
			for _, row := range page {
				if row.RowID > nextWM.MaxRowID {
					nextWM.MaxRowID = row.RowID
					nextWM.AnchorID = row.ID
					nextWM.AnchorSHA256 = row.SHA256
				}
				afterID = row.ID
				hasCursor = true
			}
			out = append(out, page...)
			if len(page) < materialReadPageSize {
				break
			}
		}
		return out, nextWM, true, nil
	}

	nextWM := wm
	var out []MaterialBatchFileRow
	afterRowID := wm.MaxRowID
	for {
		if err := ctx.Err(); err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		var page []MaterialBatchFileRow
		if err := db.Raw("SELECT rowid AS row_id, id, sha256, bytes FROM batch_files WHERE rowid > ? AND sha256 <> '' ORDER BY rowid LIMIT ?", afterRowID, materialReadPageSize).Scan(&page).Error; err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		for _, row := range page {
			if row.RowID > nextWM.MaxRowID {
				nextWM.MaxRowID = row.RowID
				nextWM.AnchorID = row.ID
				nextWM.AnchorSHA256 = row.SHA256
			}
			afterRowID = row.RowID
		}
		out = append(out, page...)
		if len(page) < materialReadPageSize {
			break
		}
	}
	return out, nextWM, false, nil
}

// BatchResultSegmentRowsSince returns replicated partial-result segments of
// running batches across every tenant inserted after wm.MaxRowID, or all of
// them keyset-paginated by composite primary key (batch_id, seq) when
// wm.MaxRowID is zero or the anchor row at wm.MaxRowID was deleted/reused
// (ADR 0120 decision 1.4, ADR 0148 decision 4). The bool reports whether a
// full table read was performed so callers replace rather than merge cached
// rows.
func (s *Store) BatchResultSegmentRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchResultSegmentRow, MaterialBatchWatermark, bool, error) {
	hasTable, err := s.hasBatchResultSegmentsTable(ctx, acrossTenants(s.reader().WithContext(ctx)).db)
	if err != nil {
		return nil, MaterialBatchWatermark{}, false, err
	}
	if !hasTable {
		return nil, MaterialBatchWatermark{}, true, nil
	}
	db := acrossTenants(s.reader().WithContext(ctx)).db
	needFull := wm.MaxRowID == 0
	if !needFull {
		if err := ctx.Err(); err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		var anchor []struct {
			BatchID string
			Seq     int
			SHA256  string
		}
		if err := db.Raw("SELECT batch_id, seq, sha256 FROM batch_result_segments WHERE rowid = ?", wm.MaxRowID).Scan(&anchor).Error; err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		if len(anchor) != 1 || anchor[0].BatchID != wm.AnchorBatchID || anchor[0].Seq != wm.AnchorSeq || anchor[0].SHA256 != wm.AnchorSHA256 {
			needFull = true
		}
	}

	if needFull {
		var nextWM MaterialBatchWatermark
		var out []MaterialBatchResultSegmentRow
		hasCursor := false
		var afterBatch string
		var afterSeq int
		for {
			if err := ctx.Err(); err != nil {
				return nil, MaterialBatchWatermark{}, false, err
			}
			var page []MaterialBatchResultSegmentRow
			var err error
			if !hasCursor {
				err = db.Raw("SELECT rowid AS row_id, batch_id, seq, sha256, bytes FROM batch_result_segments ORDER BY batch_id, seq LIMIT ?", materialReadPageSize).Scan(&page).Error
			} else {
				err = db.Raw("SELECT rowid AS row_id, batch_id, seq, sha256, bytes FROM batch_result_segments WHERE (batch_id, seq) > (?, ?) ORDER BY batch_id, seq LIMIT ?", afterBatch, afterSeq, materialReadPageSize).Scan(&page).Error
			}
			if err != nil {
				return nil, MaterialBatchWatermark{}, false, err
			}
			for _, row := range page {
				if row.RowID > nextWM.MaxRowID {
					nextWM.MaxRowID = row.RowID
					nextWM.AnchorBatchID = row.BatchID
					nextWM.AnchorSeq = row.Seq
					nextWM.AnchorSHA256 = row.SHA256
				}
				afterBatch, afterSeq = row.BatchID, row.Seq
				hasCursor = true
			}
			out = append(out, page...)
			if len(page) < materialReadPageSize {
				break
			}
		}
		return out, nextWM, true, nil
	}

	nextWM := wm
	var out []MaterialBatchResultSegmentRow
	afterRowID := wm.MaxRowID
	for {
		if err := ctx.Err(); err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		var page []MaterialBatchResultSegmentRow
		if err := db.Raw("SELECT rowid AS row_id, batch_id, seq, sha256, bytes FROM batch_result_segments WHERE rowid > ? ORDER BY rowid LIMIT ?", afterRowID, materialReadPageSize).Scan(&page).Error; err != nil {
			return nil, MaterialBatchWatermark{}, false, err
		}
		for _, row := range page {
			if row.RowID > nextWM.MaxRowID {
				nextWM.MaxRowID = row.RowID
				nextWM.AnchorBatchID = row.BatchID
				nextWM.AnchorSeq = row.Seq
				nextWM.AnchorSHA256 = row.SHA256
			}
			afterRowID = row.RowID
		}
		out = append(out, page...)
		if len(page) < materialReadPageSize {
			break
		}
	}
	return out, nextWM, false, nil
}
