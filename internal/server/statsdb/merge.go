package statsdb

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// MergeInto deterministically merges one or more archived stats.db files into
// dstPath (creating dstPath if needed). Hourly and daily analytics tables take
// per-key maxima / higher-sample observations so the result is commutative,
// associative, and idempotent regardless of source order. Tenancy records and
// NamedIDs (deployment IDs) are preserved.
func MergeInto(ctx context.Context, dstPath string, srcPaths []string) (resultErr error) {
	if len(srcPaths) == 0 {
		return nil
	}
	ordered := slices.Clone(srcPaths)
	slices.Sort(ordered)
	dst, err := Open(dstPath)
	if err != nil {
		return fmt.Errorf("open destination stats.db: %w", err)
	}
	defer func() {
		_, cpErr := dst.writer.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
		resultErr = errors.Join(resultErr, cpErr, dst.Close())
	}()
	for _, srcPath := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Stat(srcPath)
		if err != nil {
			return fmt.Errorf("stat source stats.db %s: %w", srcPath, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("source stats.db %s is not a regular file", srcPath)
		}
		src, err := Open(srcPath)
		if err != nil {
			return fmt.Errorf("open source stats.db %s: %w", srcPath, err)
		}
		mergeErr := dst.MergeFrom(ctx, src)
		closeErr := src.Close()
		if err := errors.Join(mergeErr, closeErr); err != nil {
			return fmt.Errorf("merge stats.db %s: %w", srcPath, err)
		}
	}
	return nil
}

// MergeFrom deterministically merges every analytics table and metadata record
// from src into s in a single transaction, then raises s's tenancy record to
// at least src's tenancy version.
func (s *Store) MergeFrom(ctx context.Context, src *Store) error {
	if src == nil {
		return nil
	}
	if err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := mergeGPUTimeTables(ctx, tx, src.reader); err != nil {
			return err
		}
		if err := mergeGPUCapacityTables(ctx, tx, src.reader); err != nil {
			return err
		}
		if err := mergeQualityTables(ctx, tx, src.reader); err != nil {
			return err
		}
		if err := mergeGPUTables(ctx, tx, src.reader); err != nil {
			return err
		}
		if err := mergeSchedulingTables(ctx, tx, src.reader); err != nil {
			return err
		}
		return mergeMetaTables(ctx, tx, src.reader)
	}); err != nil {
		return err
	}
	tenancy, err := src.Tenancy()
	if err != nil {
		return fmt.Errorf("read source stats.db tenancy: %w", err)
	}
	if tenancy > 0 {
		if err := s.RaiseTenancy(tenancy); err != nil {
			return fmt.Errorf("raise merged stats.db tenancy: %w", err)
		}
	}
	return nil
}

func mergeGPUTimeTables(ctx context.Context, tx *sql.Tx, src *sql.DB) error {
	for _, spec := range []struct{ table, bucketCol string }{
		{"gpu_time_hourly", "hour_ms"},
		{"gpu_time_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, deployment_id, gpu_model,
			gpu_seconds, whole_gpu_seconds, instance_seconds, max_instances FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, deployment_id, gpu_model,
			gpu_seconds, whole_gpu_seconds, instance_seconds, max_instances) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (`+spec.bucketCol+`, deployment_id, gpu_model) DO UPDATE SET
			gpu_seconds = MAX(gpu_seconds, excluded.gpu_seconds),
			whole_gpu_seconds = MAX(whole_gpu_seconds, excluded.whole_gpu_seconds),
			instance_seconds = MAX(instance_seconds, excluded.instance_seconds),
			max_instances = MAX(max_instances, excluded.max_instances)`)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("prepare %s: %w", spec.table, err)
		}
		for rows.Next() {
			var bucket, maxInst int64
			var dep uint
			var model string
			var gpuSec, wholeSec, instSec float64
			if err := rows.Scan(&bucket, &dep, &model, &gpuSec, &wholeSec, &instSec, &maxInst); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, bucket, dep, model, gpuSec, wholeSec, instSec, maxInst); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		err = errors.Join(rows.Err(), rows.Close(), stmt.Close())
		if err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	return nil
}

func mergeGPUCapacityTables(ctx context.Context, tx *sql.Tx, src *sql.DB) error {
	for _, spec := range []struct{ table, bucketCol string }{
		{"gpu_capacity_hourly", "hour_ms"},
		{"gpu_capacity_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, gpu_model, total_gpu_seconds, schedulable_gpu_seconds FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, gpu_model, total_gpu_seconds, schedulable_gpu_seconds)
			VALUES (?, ?, ?, ?) ON CONFLICT (`+spec.bucketCol+`, gpu_model) DO UPDATE SET
			total_gpu_seconds = MAX(total_gpu_seconds, excluded.total_gpu_seconds),
			schedulable_gpu_seconds = MAX(schedulable_gpu_seconds, excluded.schedulable_gpu_seconds)`)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("prepare %s: %w", spec.table, err)
		}
		for rows.Next() {
			var bucket int64
			var model string
			var totalSec, schedSec float64
			if err := rows.Scan(&bucket, &model, &totalSec, &schedSec); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, bucket, model, totalSec, schedSec); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		err = errors.Join(rows.Err(), rows.Close(), stmt.Close())
		if err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	return nil
}

func mergeQualityTables(ctx context.Context, tx *sql.Tx, src *sql.DB) error {
	for _, spec := range []struct{ table, bucketCol string }{
		{"quality_hourly", "hour_ms"},
		{"quality_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, deployment_id, priority_class,
			requests, completed, length, client_closed, interrupted, error,
			ttft_hist, e2e_hist, output_tokens, decode_ms FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		readCur, err := tx.PrepareContext(ctx, `SELECT requests, completed, length, client_closed, interrupted, error,
			ttft_hist, e2e_hist, output_tokens, decode_ms FROM `+spec.table+`
			WHERE `+spec.bucketCol+` = ? AND deployment_id = ? AND priority_class = ?`)
		if err != nil {
			_ = rows.Close()
			return err
		}
		writeCur, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO `+spec.table+` (`+spec.bucketCol+`, deployment_id, priority_class,
			requests, completed, length, client_closed, interrupted, error, ttft_hist, e2e_hist, output_tokens, decode_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			_ = readCur.Close()
			_ = rows.Close()
			return err
		}
		for rows.Next() {
			var bucket int64
			var dep uint
			var pClass string
			var cand qualityRow
			if err := rows.Scan(&bucket, &dep, &pClass,
				&cand.requests, &cand.completed, &cand.length, &cand.clientClosed, &cand.interrupted, &cand.errCount,
				&cand.ttft, &cand.e2e, &cand.outputTokens, &cand.decodeMS); err != nil {
				_ = writeCur.Close()
				_ = readCur.Close()
				_ = rows.Close()
				return err
			}
			var cur qualityRow
			curErr := readCur.QueryRowContext(ctx, bucket, dep, pClass).Scan(
				&cur.requests, &cur.completed, &cur.length, &cur.clientClosed, &cur.interrupted, &cur.errCount,
				&cur.ttft, &cur.e2e, &cur.outputTokens, &cur.decodeMS)
			if curErr != nil && !errors.Is(curErr, sql.ErrNoRows) {
				_ = writeCur.Close()
				_ = readCur.Close()
				_ = rows.Close()
				return curErr
			}
			if errors.Is(curErr, sql.ErrNoRows) || cand.betterThan(cur) {
				ttft := cand.ttft
				if ttft == nil {
					ttft = []byte{}
				}
				e2e := cand.e2e
				if e2e == nil {
					e2e = []byte{}
				}
				if _, err := writeCur.ExecContext(ctx, bucket, dep, pClass,
					cand.requests, cand.completed, cand.length, cand.clientClosed, cand.interrupted, cand.errCount,
					ttft, e2e, cand.outputTokens, cand.decodeMS); err != nil {
					_ = writeCur.Close()
					_ = readCur.Close()
					_ = rows.Close()
					return err
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close(), readCur.Close(), writeCur.Close()); err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	return nil
}

type qualityRow struct {
	requests, completed, length, clientClosed, interrupted, errCount int64
	ttft, e2e                                                        []byte
	outputTokens, decodeMS                                           int64
}

// betterThan defines a total deterministic order on quality rows so merging
// multiple members' snapshots always picks the more complete observation
// regardless of input order.
func (a qualityRow) betterThan(b qualityRow) bool {
	for _, pair := range [][2]int64{
		{a.requests, b.requests},
		{a.completed, b.completed},
		{a.outputTokens, b.outputTokens},
		{a.decodeMS, b.decodeMS},
		{a.length, b.length},
		{a.clientClosed, b.clientClosed},
		{a.interrupted, b.interrupted},
		{a.errCount, b.errCount},
	} {
		if pair[0] != pair[1] {
			return pair[0] > pair[1]
		}
	}
	if cmp := bytes.Compare(a.ttft, b.ttft); cmp != 0 {
		return cmp > 0
	}
	return bytes.Compare(a.e2e, b.e2e) > 0
}

// gpuMaxUpdate deterministically merges two GPU aggregate rows: each
// (sum, count) pair keeps the observation with more samples (tie-breaking on
// higher sum) so averages remain valid, while peaks and totals take MAX.
const gpuMaxUpdate = `
	util_sum = CASE WHEN excluded.util_n > util_n OR (excluded.util_n = util_n AND excluded.util_sum > util_sum) THEN excluded.util_sum ELSE util_sum END,
	util_n = MAX(util_n, excluded.util_n),
	util_max = MAX(util_max, excluded.util_max),
	mem_used_sum = CASE WHEN excluded.mem_used_n > mem_used_n OR (excluded.mem_used_n = mem_used_n AND excluded.mem_used_sum > mem_used_sum) THEN excluded.mem_used_sum ELSE mem_used_sum END,
	mem_used_n = MAX(mem_used_n, excluded.mem_used_n),
	mem_used_max = MAX(mem_used_max, excluded.mem_used_max),
	mem_total = MAX(mem_total, excluded.mem_total),
	power_sum = CASE WHEN excluded.power_n > power_n OR (excluded.power_n = power_n AND excluded.power_sum > power_sum) THEN excluded.power_sum ELSE power_sum END,
	power_n = MAX(power_n, excluded.power_n),
	temp_sum = CASE WHEN excluded.temp_n > temp_n OR (excluded.temp_n = temp_n AND excluded.temp_sum > temp_sum) THEN excluded.temp_sum ELSE temp_sum END,
	temp_n = MAX(temp_n, excluded.temp_n),
	temp_max = MAX(temp_max, excluded.temp_max)`

func mergeGPUTables(ctx context.Context, tx *sql.Tx, src *sql.DB) error {
	// Per-card tables (carry gpu_model as a value column).
	for _, spec := range []struct{ table, bucketCol string }{
		{"gpu_hourly", "hour_ms"},
		{"gpu_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, node_uuid, gpu_index, gpu_uuid, gpu_model, `+gpuNames+` FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, node_uuid, gpu_index, gpu_uuid, gpu_model, `+gpuNames+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (`+spec.bucketCol+`, node_uuid, gpu_index, gpu_uuid) DO UPDATE SET
			gpu_model = MAX(gpu_model, excluded.gpu_model), `+gpuMaxUpdate)
		if err != nil {
			_ = rows.Close()
			return err
		}
		for rows.Next() {
			var bucket int64
			var nodeUUID, gpuUUID, model string
			var gpuIdx int
			var g rollup.GPU
			dest := append([]any{&bucket, &nodeUUID, &gpuIdx, &gpuUUID, &model}, scanGPU(&g)...)
			if err := rows.Scan(dest...); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, append([]any{bucket, nodeUUID, gpuIdx, gpuUUID, model}, gpuArgs(g)...)...); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close(), stmt.Close()); err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	// Per-node tables.
	for _, spec := range []struct{ table, bucketCol string }{
		{"gpu_node_hourly", "hour_ms"},
		{"gpu_node_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, node_uuid, gpu_model, `+gpuNames+` FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, node_uuid, gpu_model, `+gpuNames+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (`+spec.bucketCol+`, node_uuid, gpu_model) DO UPDATE SET `+gpuMaxUpdate)
		if err != nil {
			_ = rows.Close()
			return err
		}
		for rows.Next() {
			var bucket int64
			var nodeUUID, model string
			var g rollup.GPU
			dest := append([]any{&bucket, &nodeUUID, &model}, scanGPU(&g)...)
			if err := rows.Scan(dest...); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, append([]any{bucket, nodeUUID, model}, gpuArgs(g)...)...); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close(), stmt.Close()); err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	// Per-model tables.
	for _, spec := range []struct{ table, bucketCol string }{
		{"gpu_model_hourly", "hour_ms"},
		{"gpu_model_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, gpu_model, `+gpuNames+` FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, gpu_model, `+gpuNames+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (`+spec.bucketCol+`, gpu_model) DO UPDATE SET `+gpuMaxUpdate)
		if err != nil {
			_ = rows.Close()
			return err
		}
		for rows.Next() {
			var bucket int64
			var model string
			var g rollup.GPU
			dest := append([]any{&bucket, &model}, scanGPU(&g)...)
			if err := rows.Scan(dest...); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, append([]any{bucket, model}, gpuArgs(g)...)...); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close(), stmt.Close()); err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	return nil
}

func mergeSchedulingTables(ctx context.Context, tx *sql.Tx, src *sql.DB) error {
	for _, spec := range []struct{ table, bucketCol string }{
		{"sched_reason_hourly", "hour_ms"},
		{"sched_reason_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, reason, events FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, reason, events) VALUES (?, ?, ?)
			ON CONFLICT (`+spec.bucketCol+`, reason) DO UPDATE SET events = MAX(events, excluded.events)`)
		if err != nil {
			_ = rows.Close()
			return err
		}
		for rows.Next() {
			var bucket, events int64
			var reason string
			if err := rows.Scan(&bucket, &reason, &events); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, bucket, reason, events); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close(), stmt.Close()); err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	for _, spec := range []struct{ table, bucketCol string }{
		{"sched_card_hourly", "hour_ms"},
		{"sched_card_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, node_uuid, gpu_index, switches FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, node_uuid, gpu_index, switches) VALUES (?, ?, ?, ?)
			ON CONFLICT (`+spec.bucketCol+`, node_uuid, gpu_index) DO UPDATE SET switches = MAX(switches, excluded.switches)`)
		if err != nil {
			_ = rows.Close()
			return err
		}
		for rows.Next() {
			var bucket, switches int64
			var nodeUUID string
			var gpuIdx int
			if err := rows.Scan(&bucket, &nodeUUID, &gpuIdx, &switches); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, bucket, nodeUUID, gpuIdx, switches); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close(), stmt.Close()); err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	for _, spec := range []struct{ table, bucketCol string }{
		{"sched_deployment_hourly", "hour_ms"},
		{"sched_deployment_daily", "day"},
	} {
		rows, err := src.QueryContext(ctx, `SELECT `+spec.bucketCol+`, deployment_id,
			awake_seconds, present_seconds, yielded, yielded_to, wakes FROM `+spec.table)
		if err != nil {
			return fmt.Errorf("read %s: %w", spec.table, err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO `+spec.table+` (`+spec.bucketCol+`, deployment_id,
			awake_seconds, present_seconds, yielded, yielded_to, wakes) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (`+spec.bucketCol+`, deployment_id) DO UPDATE SET
			awake_seconds = MAX(awake_seconds, excluded.awake_seconds),
			present_seconds = MAX(present_seconds, excluded.present_seconds),
			yielded = MAX(yielded, excluded.yielded),
			yielded_to = MAX(yielded_to, excluded.yielded_to),
			wakes = MAX(wakes, excluded.wakes)`)
		if err != nil {
			_ = rows.Close()
			return err
		}
		for rows.Next() {
			var bucket, awake, present, yielded, yieldedTo, wakes int64
			var dep uint
			if err := rows.Scan(&bucket, &dep, &awake, &present, &yielded, &yieldedTo, &wakes); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
			if _, err := stmt.ExecContext(ctx, bucket, dep, awake, present, yielded, yieldedTo, wakes); err != nil {
				_ = stmt.Close()
				_ = rows.Close()
				return err
			}
		}
		if err := errors.Join(rows.Err(), rows.Close(), stmt.Close()); err != nil {
			return fmt.Errorf("merge %s: %w", spec.table, err)
		}
	}
	return nil
}

func mergeMetaTables(ctx context.Context, tx *sql.Tx, src *sql.DB) error {
	rows, err := src.QueryContext(ctx, `SELECT day FROM rolled_days`)
	if err != nil {
		return fmt.Errorf("read rolled_days: %w", err)
	}
	for rows.Next() {
		var day int64
		if err := rows.Scan(&day); err != nil {
			_ = rows.Close()
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rolled_days (day) VALUES (?)`, day); err != nil {
			_ = rows.Close()
			return err
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	bfRows, err := src.QueryContext(ctx, `SELECT kind, through_ms, done FROM backfill`)
	if err != nil {
		return fmt.Errorf("read backfill: %w", err)
	}
	for bfRows.Next() {
		var kind string
		var throughMS int64
		var done int
		if err := bfRows.Scan(&kind, &throughMS, &done); err != nil {
			_ = bfRows.Close()
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO backfill (kind, through_ms, done) VALUES (?, ?, ?)
			ON CONFLICT (kind) DO UPDATE SET
			through_ms = CASE
				WHEN excluded.done > done THEN excluded.through_ms
				WHEN done > excluded.done THEN through_ms
				ELSE MIN(through_ms, excluded.through_ms)
			END,
			done = MAX(done, excluded.done)`, kind, throughMS, done); err != nil {
			_ = bfRows.Close()
			return err
		}
	}
	if err := errors.Join(bfRows.Err(), bfRows.Close()); err != nil {
		return err
	}

	impRows, err := src.QueryContext(ctx, `SELECT kind, imported_at_ms FROM replicated_import`)
	if err != nil {
		return fmt.Errorf("read replicated_import: %w", err)
	}
	for impRows.Next() {
		var kind string
		var importedAt int64
		if err := impRows.Scan(&kind, &importedAt); err != nil {
			_ = impRows.Close()
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO replicated_import (kind, imported_at_ms) VALUES (?, ?)
			ON CONFLICT (kind) DO UPDATE SET imported_at_ms = MIN(imported_at_ms, excluded.imported_at_ms)`, kind, importedAt); err != nil {
			_ = impRows.Close()
			return err
		}
	}
	return errors.Join(impRows.Err(), impRows.Close())
}
