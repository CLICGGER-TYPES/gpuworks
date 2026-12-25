package logstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"gpuworks.ai/gpuworks/internal/sqliteutil"
	"gpuworks.ai/gpuworks/internal/stallwatch"
)

// DefaultSyncBatchLimit bounds the row count of one incremental log sync export.
const DefaultSyncBatchLimit = 5_000

// DefaultSyncMaxBytes is the soft raw byte budget of one incremental log sync
// export (always allowing at least 1 row) so large log lines never exceed the
// receiver's uncompressed batch limit and wedge replication.
const DefaultSyncMaxBytes = 16 << 20

// ErrInvalidSyncBatch is returned when a sync batch carries malformed metadata
// such as a non-YYYYMMDD partition day.
var ErrInvalidSyncBatch = errors.New("logstore: invalid sync batch")

// SyncDayBatch carries entries from one UTC-day partition with their exact
// origin row IDs preserved for ContextLogs anchors and pagination cursors.
type SyncDayBatch struct {
	Day     string  `json:"day"`
	Entries []Entry `json:"entries"`
}

// SyncBatch is one incremental cursor batch of log entries across partitions.
type SyncBatch struct {
	Days       []SyncDayBatch `json:"days,omitempty"`
	ActiveDays []string       `json:"active_days,omitempty"`
	HasMore    bool           `json:"has_more,omitempty"`
}

// SyncExportOptions configures ExportAfterWithOptions.
type SyncExportOptions struct {
	Limit          int
	MaxBytes       int
	SkipThroughDay string
}

// validSyncDay validates a strict 8-digit calendar YYYYMMDD day name so peer
// input can never inject SQL into dynamic partition table names.
func validSyncDay(day string) (int64, error) {
	if len(day) != 8 {
		return 0, fmt.Errorf("%w: invalid partition day %q", ErrInvalidSyncBatch, day)
	}
	for i := range 8 {
		if day[i] < '0' || day[i] > '9' {
			return 0, fmt.Errorf("%w: invalid partition day %q", ErrInvalidSyncBatch, day)
		}
	}
	start, err := partitionStartMS(day)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidSyncBatch, err)
	}
	return start, nil
}

// OpenSQLiteReplica opens a shadow replica logs.db with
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
	var writer *sql.DB
	if isNew {
		// auto_vacuum must be set before journal_mode=WAL initializes page 1.
		writer, err = sql.Open("sqlite", path)
		if err != nil {
			return nil, fmt.Errorf("open sqlite replica: %w", err)
		}
		writer.SetMaxOpenConns(1)
		for _, pragma := range []string{
			"PRAGMA auto_vacuum=INCREMENTAL;",
			"PRAGMA journal_mode=WAL;",
			"PRAGMA busy_timeout=5000;",
			"PRAGMA synchronous=NORMAL;",
		} {
			if _, pErr := writer.Exec(pragma); pErr != nil {
				_ = writer.Close()
				return nil, fmt.Errorf("pragma %q: %w", pragma, pErr)
			}
		}
	} else {
		writer, err = openPooled(path, 1)
		if err != nil {
			return nil, err
		}
	}
	reader, err := openPooled(path, 4)
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	s := &sqliteStore{writer: writer, reader: reader}
	if err := s.migrateLegacy(); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("migrate legacy logstore replica: %w", err)
	}
	return s, nil
}

// ExportAfter reads up to limit log entries across UTC-day partitions (newest
// day first so live data is never starved behind historical backfill) with
// id > cursors[day], using the read pool.
func ExportAfter(ctx context.Context, st Store, cursors map[string]int64, limit int) (SyncBatch, error) {
	return ExportAfterWithOptions(ctx, st, cursors, SyncExportOptions{Limit: limit})
}

// ExportAfterWithOptions exports incremental log rows newest-day-first while
// skipping any day <= opts.SkipThroughDay and bounding batch size by both row
// count (opts.Limit) and soft raw byte budget (opts.MaxBytes, always allowing
// at least 1 row).
func ExportAfterWithOptions(ctx context.Context, st Store, cursors map[string]int64, opts SyncExportOptions) (SyncBatch, error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return SyncBatch{}, errors.New("logstore: incremental sync requires SQLite store")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultSyncBatchLimit
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultSyncMaxBytes
	}
	// listPartitions returns newest-first: replicate newest days first so live
	// data is never starved behind historical backfill.
	days, err := listPartitions(s.reader)
	if err != nil {
		return SyncBatch{}, err
	}
	batch := SyncBatch{ActiveDays: days}
	remaining := limit
	usedBytes := 0
	totalRows := 0

	for _, day := range days {
		if opts.SkipThroughDay != "" && day <= opts.SkipThroughDay {
			continue
		}
		if remaining <= 0 {
			// Check whether an older unskipped day still has unsynced rows.
			has, checkErr := s.dayHasRowsAfter(ctx, day, cursors[day])
			if checkErr != nil {
				return SyncBatch{}, checkErr
			}
			if has {
				batch.HasMore = true
				break
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return SyncBatch{}, err
		}
		afterID := cursors[day]
		table := partitionPrefix + day
		rows, err := s.reader.QueryContext(ctx, fmt.Sprintf(
			`SELECT id, ts, instance, node, level, source, line FROM %s WHERE id > ? ORDER BY id ASC LIMIT ?`, table),
			afterID, remaining+1)
		if err != nil {
			return SyncBatch{}, err
		}
		var dayEntries []Entry
		byteLimitHit := false
		for rows.Next() {
			if len(dayEntries) >= remaining {
				batch.HasMore = true
				break
			}
			var e Entry
			if err := rows.Scan(&e.ID, &e.TimeMS, &e.Instance, &e.Node, &e.Level, &e.Source, &e.Line); err != nil {
				_ = rows.Close()
				return SyncBatch{}, err
			}
			rowBytes := len(e.Line) + len(e.Instance) + len(e.Node) + len(e.Level) + len(e.Source) + 128
			if totalRows > 0 && usedBytes+rowBytes > maxBytes {
				batch.HasMore = true
				byteLimitHit = true
				break
			}
			dayEntries = append(dayEntries, e)
			usedBytes += rowBytes
			totalRows++
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return SyncBatch{}, rowErr
		}
		if len(dayEntries) > 0 {
			batch.Days = append(batch.Days, SyncDayBatch{Day: day, Entries: dayEntries})
			remaining -= len(dayEntries)
		}
		if batch.HasMore || byteLimitHit {
			break
		}
	}
	return batch, nil
}

func (s *sqliteStore) dayHasRowsAfter(ctx context.Context, day string, afterID int64) (bool, error) {
	var exists int
	err := s.reader.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT EXISTS(SELECT 1 FROM %s%s WHERE id > ? LIMIT 1)`, partitionPrefix, day), afterID).Scan(&exists)
	return exists == 1, err
}

// ApplySyncBatch writes a SyncBatch into a shadow SQLite log store in one
// transaction, validating every partition day strictly before starting the
// transaction and updating partitionsReady only after Commit succeeds.
func ApplySyncBatch(ctx context.Context, st Store, batch SyncBatch) error {
	s, ok := st.(*sqliteStore)
	if !ok {
		return errors.New("logstore: apply sync batch requires SQLite store")
	}
	if len(batch.Days) == 0 {
		return nil
	}
	dayStarts := make([]int64, len(batch.Days))
	for i, dayBatch := range batch.Days {
		start, err := validSyncDay(dayBatch.Day)
		if err != nil {
			return err
		}
		dayStarts[i] = start
	}

	defer stallwatch.Begin("log replica apply")()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var ensuredDays []string
	for i, dayBatch := range batch.Days {
		if len(dayBatch.Entries) == 0 {
			continue
		}
		// Use memo-less ensurePartition inside the transaction and update
		// s.partitionsReady only after tx.Commit() succeeds.
		if _, cached := s.partitionsReady.Load(dayBatch.Day); !cached {
			if err := ensurePartition(tx, dayStarts[i]); err != nil {
				return fmt.Errorf("ensure replica partition %s: %w", dayBatch.Day, err)
			}
			ensuredDays = append(ensuredDays, dayBatch.Day)
		}
		name := partitionPrefix + dayBatch.Day
		stmt, err := tx.PrepareContext(ctx, fmt.Sprintf(
			`INSERT OR IGNORE INTO %s(id, ts, instance, node, level, source, line) VALUES (?,?,?,?,?,?,?)`, name))
		if err != nil {
			return err
		}
		for _, e := range dayBatch.Entries {
			if _, err := stmt.ExecContext(ctx, e.ID, e.TimeMS, e.Instance, e.Node, e.Level, e.Source, e.Line); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		if err := stmt.Close(); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, d := range ensuredDays {
		s.partitionsReady.Store(d, struct{}{})
	}
	return nil
}

// SyncCursors returns the highest row ID stored per UTC-day partition.
func SyncCursors(st Store) (map[string]int64, error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return nil, errors.New("logstore: sync cursors require SQLite store")
	}
	days, err := listPartitions(s.reader)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(days))
	for _, day := range days {
		var maxID int64
		if err := s.reader.QueryRow(fmt.Sprintf(`SELECT COALESCE(MAX(id), 0) FROM %s%s`, partitionPrefix, day)).Scan(&maxID); err != nil {
			return nil, err
		}
		out[day] = maxID
	}
	return out, nil
}

// WatermarkMS returns the newest log entry timestamp across partitions (0 when empty).
func WatermarkMS(st Store) (int64, error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return 0, nil
	}
	days, err := listPartitions(s.reader)
	if err != nil || len(days) == 0 {
		return 0, err
	}
	for _, day := range days {
		var maxTS sql.NullInt64
		if err := s.reader.QueryRow(fmt.Sprintf(`SELECT MAX(ts) FROM %s%s`, partitionPrefix, day)).Scan(&maxTS); err != nil {
			return 0, err
		}
		if maxTS.Valid {
			return maxTS.Int64, nil
		}
	}
	return 0, nil
}

// EarliestDayMS returns the start timestamp (unix ms) of the oldest UTC-day
// partition present in st, or ok=false when st holds no partitions.
func EarliestDayMS(st Store) (int64, bool, error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return 0, false, nil
	}
	days, err := listPartitions(s.reader)
	if err != nil || len(days) == 0 {
		return 0, false, err
	}
	start, err := partitionStartMS(days[len(days)-1])
	return start, err == nil, err
}

// DropOldestDay drops the oldest UTC-day partition (including its FTS5 table)
// and returns the dropped day name ("YYYYMMDD"), whether no partitions remain,
// and any error.
func DropOldestDay(ctx context.Context, st Store) (droppedDay string, empty bool, err error) {
	s, ok := st.(*sqliteStore)
	if !ok {
		return "", false, nil
	}
	days, err := listPartitions(s.writer)
	if err != nil {
		return "", false, err
	}
	if len(days) == 0 {
		return "", true, nil
	}
	oldest := days[len(days)-1]
	name := partitionPrefix + oldest
	// Invalidate memo before committing the drop so concurrent writers never
	// skip ensurePartition after the tables disappear.
	s.partitionsReady.Delete(oldest)
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s_fts`, name)); err != nil {
		return "", false, err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s`, name)); err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return oldest, len(days) == 1, nil
}

// IncrementalVacuum reclaims up to pages freelist pages (0 = all) and runs a
// WAL checkpoint so dropped replica partitions return disk space.
func IncrementalVacuum(ctx context.Context, st Store, pages int) error {
	s, ok := st.(*sqliteStore)
	if !ok {
		return nil
	}
	if pages > 0 {
		if _, err := s.writer.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, pages)); err != nil {
			return err
		}
	} else {
		if _, err := s.writer.ExecContext(ctx, `PRAGMA incremental_vacuum`); err != nil {
			return err
		}
	}
	_, err := s.writer.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}
