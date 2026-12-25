package tsdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"

	"gpuworks.ai/gpuworks/internal/sqliteutil"
	"gpuworks.ai/gpuworks/internal/stallwatch"
)

// DefaultSyncBatchLimit bounds one incremental metrics sync export.
const DefaultSyncBatchLimit = 10_000

// SyncSeries describes one metric series referenced by index in SyncBatch.
type SyncSeries struct {
	Metric     string `json:"m"`
	LabelsJSON string `json:"l"`
}

// SyncSample is one sample row with its origin SQLite rowid preserved so the
// receiver can derive its exact catch-up cursor from MAX(rowid).
type SyncSample struct {
	RowID     int64   `json:"r"`
	SeriesIdx int     `json:"s"`
	TimeMS    int64   `json:"t"`
	Value     float64 `json:"v"`
}

// SyncBatch is one incremental cursor batch of metric samples.
type SyncBatch struct {
	Series    []SyncSeries `json:"series,omitempty"`
	Samples   []SyncSample `json:"samples,omitempty"`
	LastRowID int64        `json:"last_row_id,omitempty"`
	HasMore   bool         `json:"has_more,omitempty"`
	Reset     bool         `json:"reset,omitempty"`
}

// OpenSQLiteReplica opens a shadow replica metrics.db with
// PRAGMA auto_vacuum = INCREMENTAL enabled on newly created files so headroom
// eviction can reclaim pages without a full blocking VACUUM (ADR 0155).
func OpenSQLiteReplica(path string) (result Store, err error) {
	defer func() { err = sqliteutil.WrapOpenError(path, err) }()
	isNew := false
	if path != "" && path != ":memory:" {
		if info, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) || (statErr == nil && info.Size() == 0) {
			isNew = true
		}
	}
	var dsn string
	if isNew {
		// auto_vacuum must be configured before journal_mode=WAL writes page 1.
		dsn = path + "?_pragma=auto_vacuum(INCREMENTAL)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	} else {
		dsn = path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite replica: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &sqliteStore{db: db, reader: db, ids: make(map[string]int64)}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if path == "" || path == ":memory:" {
		return s, nil
	}
	reader, err := sql.Open("sqlite", path+"?_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite replica (read pool): %w", err)
	}
	reader.SetMaxOpenConns(4)
	if err := reader.Ping(); err != nil {
		_ = reader.Close()
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite replica (read pool): %w", err)
	}
	s.reader = reader
	return s, nil
}

// ExportAfter reads up to limit samples with samples.rowid > afterRowID in
// ascending rowid order using the query-only read pool. When minTSMS > 0,
// samples older than minTSMS are skipped so receiver eviction does not thrash.
func ExportAfter(ctx context.Context, st Store, afterRowID int64, limit int, minTSMS ...int64) (SyncBatch, error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return SyncBatch{}, errors.New("tsdb: incremental sync requires SQLite store")
	}
	if limit <= 0 {
		limit = DefaultSyncBatchLimit
	}
	var floorTS int64
	if len(minTSMS) > 0 && minTSMS[0] > 0 {
		floorTS = minTSMS[0]
	}
	batch, err := s.exportAfter(ctx, afterRowID, limit, floorTS)
	if err != nil {
		return SyncBatch{}, err
	}
	if len(batch.Samples) == 0 && afterRowID > 0 {
		var maxRowID int64
		if err := s.reader.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid), 0) FROM samples`).Scan(&maxRowID); err != nil {
			return SyncBatch{}, err
		}
		// If the origin emptied and restarted rowids below the receiver's
		// cursor, reset from 0 so new rows are not skipped.
		if maxRowID > 0 && maxRowID < afterRowID {
			batch, err = s.exportAfter(ctx, 0, limit, floorTS)
			if err != nil {
				return SyncBatch{}, err
			}
			batch.Reset = true
		}
	}
	return batch, nil
}

func (s *sqliteStore) exportAfter(ctx context.Context, afterRowID int64, limit int, floorTS int64) (SyncBatch, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT sp.rowid, sr.metric, sr.labels_json, sp.ts_ms, sp.value
		FROM samples sp
		JOIN series sr ON sr.id = sp.series_id
		WHERE sp.rowid > ? AND sp.ts_ms >= ?
		ORDER BY sp.rowid ASC
		LIMIT ?`, afterRowID, floorTS, limit+1)
	if err != nil {
		return SyncBatch{}, err
	}
	defer func() { _ = rows.Close() }()

	type seriesKey struct {
		metric     string
		labelsJSON string
	}
	indexBySeries := make(map[seriesKey]int)
	var batch SyncBatch
	for rows.Next() {
		if len(batch.Samples) >= limit {
			batch.HasMore = true
			break
		}
		var rowID, tsMS int64
		var metric, labelsJSON string
		var value float64
		if err := rows.Scan(&rowID, &metric, &labelsJSON, &tsMS, &value); err != nil {
			return SyncBatch{}, err
		}
		if math.IsNaN(value) || math.IsInf(value, 0) {
			batch.LastRowID = rowID
			continue
		}
		key := seriesKey{metric: metric, labelsJSON: labelsJSON}
		idx, ok := indexBySeries[key]
		if !ok {
			idx = len(batch.Series)
			indexBySeries[key] = idx
			batch.Series = append(batch.Series, SyncSeries{Metric: metric, LabelsJSON: labelsJSON})
		}
		batch.Samples = append(batch.Samples, SyncSample{
			RowID:     rowID,
			SeriesIdx: idx,
			TimeMS:    tsMS,
			Value:     value,
		})
		batch.LastRowID = rowID
	}
	if err := rows.Err(); err != nil {
		return SyncBatch{}, err
	}
	return batch, nil
}

// ApplySyncBatch writes a SyncBatch into a shadow SQLite store in a single
// transaction, preserving each sample's origin rowid so SyncCursor stays exact.
func ApplySyncBatch(ctx context.Context, st Store, batch SyncBatch) error {
	s, ok := st.(*sqliteStore)
	if !ok {
		return errors.New("tsdb: apply sync batch requires SQLite store")
	}
	if len(batch.Samples) == 0 && !batch.Reset {
		return nil
	}
	defer stallwatch.Begin("metrics replica apply")()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if batch.Reset {
		if _, err := tx.ExecContext(ctx, `DELETE FROM samples`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM series`); err != nil {
			return err
		}
	}

	insSeries, err := tx.PrepareContext(ctx, `
		INSERT INTO series(metric, labels_key, labels_json, instance, deployment, node)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(labels_key) DO UPDATE SET
			instance = excluded.instance,
			deployment = excluded.deployment,
			node = excluded.node
		WHERE series.instance IS NOT excluded.instance
			OR series.deployment IS NOT excluded.deployment
			OR series.node IS NOT excluded.node`)
	if err != nil {
		return err
	}
	defer func() { _ = insSeries.Close() }()

	selSeries, err := tx.PrepareContext(ctx, `SELECT id FROM series WHERE labels_key = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = selSeries.Close() }()

	insSample, err := tx.PrepareContext(ctx,
		`INSERT OR REPLACE INTO samples(rowid, series_id, ts_ms, value) VALUES(?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = insSample.Close() }()

	added := make(map[string]int64)
	seriesIDs := make([]int64, len(batch.Series))
	for i, sr := range batch.Series {
		var labels map[string]string
		if sr.LabelsJSON != "" && sr.LabelsJSON != "{}" {
			if err := json.Unmarshal([]byte(sr.LabelsJSON), &labels); err != nil {
				return fmt.Errorf("decode series labels: %w", err)
			}
		}
		if labels == nil {
			labels = map[string]string{}
		}
		key := labelsKey(sr.Metric, labels)
		var id int64
		var found bool
		if !batch.Reset {
			id, found = s.ids[key]
		}
		if !found {
			id, found = added[key]
		}
		if !found {
			lblJSON := sr.LabelsJSON
			if lblJSON == "" {
				lblJSON = "{}"
			}
			if _, err := insSeries.ExecContext(ctx,
				sr.Metric, key, lblJSON,
				nullableLabel(labels, "instance"),
				nullableLabel(labels, "deployment"),
				nullableLabel(labels, "node"),
			); err != nil {
				return fmt.Errorf("upsert replica series: %w", err)
			}
			if err := selSeries.QueryRowContext(ctx, key).Scan(&id); err != nil {
				return fmt.Errorf("select replica series id: %w", err)
			}
			added[key] = id
		}
		seriesIDs[i] = id
	}

	for _, sm := range batch.Samples {
		if sm.SeriesIdx < 0 || sm.SeriesIdx >= len(seriesIDs) {
			return fmt.Errorf("invalid series index %d", sm.SeriesIdx)
		}
		if math.IsNaN(sm.Value) || math.IsInf(sm.Value, 0) {
			continue
		}
		if sm.RowID > 0 {
			if _, err := insSample.ExecContext(ctx, sm.RowID, seriesIDs[sm.SeriesIdx], sm.TimeMS, sm.Value); err != nil {
				return fmt.Errorf("insert replica sample: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO samples(series_id, ts_ms, value) VALUES(?, ?, ?)`,
				seriesIDs[sm.SeriesIdx], sm.TimeMS, sm.Value); err != nil {
				return fmt.Errorf("insert replica sample: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if batch.Reset {
		s.ids = make(map[string]int64, len(added))
	} else if len(s.ids)+len(added) > seriesIDCacheMax {
		s.ids = make(map[string]int64, len(added))
	}
	for k, v := range added {
		s.ids[k] = v
	}
	return nil
}

// SyncCursor returns the highest sample rowid stored in st (0 when empty).
func SyncCursor(st Store) (int64, error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return 0, errors.New("tsdb: sync cursor requires SQLite store")
	}
	var maxRowID int64
	if err := s.reader.QueryRow(`SELECT COALESCE(MAX(rowid), 0) FROM samples`).Scan(&maxRowID); err != nil {
		return 0, err
	}
	return maxRowID, nil
}

// WatermarkMS returns the newest sample timestamp in st (0 when empty).
func WatermarkMS(st Store) (int64, error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return 0, nil
	}
	var maxTS int64
	if err := s.reader.QueryRow(`SELECT COALESCE(MAX(ts_ms), 0) FROM samples`).Scan(&maxTS); err != nil {
		return 0, err
	}
	return maxTS, nil
}

// EarliestAndLatestMS returns the oldest and newest sample timestamps in st.
func EarliestAndLatestMS(st Store) (earliest, latest int64, ok bool, err error) {
	s, isSQLite := st.(*sqliteStore)
	if !isSQLite {
		return 0, 0, false, nil
	}
	var minTS, maxTS sql.NullInt64
	if err := s.reader.QueryRow(`SELECT MIN(ts_ms), MAX(ts_ms) FROM samples`).Scan(&minTS, &maxTS); err != nil {
		return 0, 0, false, err
	}
	if !minTS.Valid || !maxTS.Valid {
		return 0, 0, false, nil
	}
	return minTS.Int64, maxTS.Int64, true, nil
}

// IncrementalVacuum reclaims up to pages freelist pages (0 = all) and runs a
// passive WAL checkpoint so deleted replica data actually returns bytes to the
// filesystem.
func IncrementalVacuum(ctx context.Context, st Store, pages int) error {
	s, ok := st.(*sqliteStore)
	if !ok {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if pages > 0 {
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, pages)); err != nil {
			return err
		}
	} else {
		if _, err := s.db.ExecContext(ctx, `PRAGMA incremental_vacuum`); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}
