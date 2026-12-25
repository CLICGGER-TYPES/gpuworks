package statsdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// replicatedImportDDL records which kinds of this member's local stats.db
// have been imported once into the replicated main database (ADR 0120
// "存量与混跑"). The table is additive so schemaVersion stays unchanged.
const replicatedImportDDL = `CREATE TABLE IF NOT EXISTS replicated_import (
	kind TEXT PRIMARY KEY,
	imported_at_ms INTEGER NOT NULL
)`

// replicatedImportMetaDDL persists a stable identifier for this local
// stats.db file before any import begins, so the replicated database can
// deduplicate retries after a crash or unknown-outcome transport error.
const replicatedImportMetaDDL = `CREATE TABLE IF NOT EXISTS replicated_import_meta (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	import_id TEXT NOT NULL
)`

// ImportID returns the persistent random identifier of this local stats.db
// file, creating and storing one before the first import attempt.
func (s *Store) ImportID(ctx context.Context) (string, error) {
	var id string
	err := s.reader.QueryRowContext(ctx, `SELECT import_id FROM replicated_import_meta WHERE id = 1`).Scan(&id)
	if err == nil && id != "" {
		return id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	candidate := hex.EncodeToString(raw[:])
	if _, err := s.writer.ExecContext(ctx,
		`INSERT OR IGNORE INTO replicated_import_meta (id, import_id) VALUES (1, ?)`, candidate,
	); err != nil {
		return "", err
	}
	if err := s.writer.QueryRowContext(ctx, `SELECT import_id FROM replicated_import_meta WHERE id = 1`).Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

// Imported reports whether kind has already been imported from this local
// stats.db into the replicated database.
func (s *Store) Imported(ctx context.Context, kind Kind) (bool, error) {
	var n int
	err := s.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM replicated_import WHERE kind = ?`, string(kind)).Scan(&n)
	return n > 0, err
}

// MarkImported records that kind has been imported into the replicated
// database so restarts never import it again.
func (s *Store) MarkImported(ctx context.Context, kind Kind, atMS int64) error {
	_, err := s.writer.ExecContext(ctx,
		`INSERT INTO replicated_import (kind, imported_at_ms) VALUES (?, ?)
		 ON CONFLICT (kind) DO UPDATE SET imported_at_ms = excluded.imported_at_ms`,
		string(kind), atMS)
	return err
}

// ExportQualityHours reads every quality_hourly row from this local stats.db
// for one-time additive import into the replicated database.
func (s *Store) ExportQualityHours(ctx context.Context) (map[rollup.QualityKey]rollup.Quality, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT hour_ms, deployment_id, priority_class,
		requests, completed, length, client_closed, interrupted, error,
		ttft_hist, e2e_hist, output_tokens, decode_ms FROM quality_hourly`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[rollup.QualityKey]rollup.Quality{}
	for rows.Next() {
		var k rollup.QualityKey
		var ttft, e2e []byte
		var q rollup.Quality
		if err := rows.Scan(&k.HourMS, &k.DeploymentID, &k.PriorityClass,
			&q.Requests, &q.Completed, &q.Length, &q.ClientClosed, &q.Interrupted, &q.Error,
			&ttft, &e2e, &q.OutputTokens, &q.DecodeMS); err != nil {
			return nil, err
		}
		if q.TTFT, err = rollup.DecodeHistogram(ttft); err != nil {
			return nil, err
		}
		if q.EndToEnd, err = rollup.DecodeHistogram(e2e); err != nil {
			return nil, err
		}
		cur := out[k]
		cur.Add(q)
		out[k] = cur
	}
	return out, rows.Err()
}

// ExportGPUHours reads every gpu_hourly row from this local stats.db for
// one-time additive import into the replicated database.
func (s *Store) ExportGPUHours(ctx context.Context) (map[rollup.GPUKey]rollup.GPU, map[rollup.GPUKey]string, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT hour_ms, node_uuid, gpu_index, gpu_uuid, gpu_model, `+gpuNames+` FROM gpu_hourly`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := map[rollup.GPUKey]rollup.GPU{}
	models := map[rollup.GPUKey]string{}
	for rows.Next() {
		var k rollup.GPUKey
		var model string
		var g rollup.GPU
		dest := append([]any{&k.HourMS, &k.NodeUUID, &k.GPUIndex, &k.GPUUUID, &model}, scanGPU(&g)...)
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		cur := out[k]
		cur.Add(g)
		out[k] = cur
		if model != "" {
			named := k
			named.HourMS = 0
			models[named] = model
		}
	}
	return out, models, rows.Err()
}

// ExportSchedulingHoursBefore reads scheduling activity hour rows strictly
// older than beforeMS from this local stats.db for one-time MAX-merge import
// of pre-cutoff hours whose raw events have already been pruned (ADR 0120).
func (s *Store) ExportSchedulingHoursBefore(ctx context.Context, beforeMS int64) ([]SchedulingHour, error) {
	if beforeMS <= 0 {
		return nil, nil
	}
	byHour := map[int64]*SchedulingHour{}
	getHour := func(h int64) *SchedulingHour {
		cur := byHour[h]
		if cur == nil {
			cur = &SchedulingHour{HourMS: h, Reasons: map[string]int64{}}
			byHour[h] = cur
		}
		return cur
	}
	if err := exportSchedulingRows(ctx, s.reader,
		`SELECT hour_ms, reason, events FROM sched_reason_hourly WHERE hour_ms < ?`, beforeMS,
		func(rows *sql.Rows) error {
			var h, n int64
			var reason string
			if err := rows.Scan(&h, &reason, &n); err != nil {
				return err
			}
			getHour(h).Reasons[reason] = n
			return nil
		}); err != nil {
		return nil, err
	}
	if err := exportSchedulingRows(ctx, s.reader,
		`SELECT hour_ms, node_uuid, gpu_index, switches FROM sched_card_hourly WHERE hour_ms < ?`, beforeMS,
		func(rows *sql.Rows) error {
			var h int64
			var c SchedulingCard
			if err := rows.Scan(&h, &c.NodeUUID, &c.GPU, &c.Switches); err != nil {
				return err
			}
			getHour(h).Cards = append(getHour(h).Cards, c)
			return nil
		}); err != nil {
		return nil, err
	}
	if err := exportSchedulingRows(ctx, s.reader,
		`SELECT hour_ms, deployment_id, awake_seconds, present_seconds, yielded, yielded_to, wakes FROM sched_deployment_hourly WHERE hour_ms < ?`, beforeMS,
		func(rows *sql.Rows) error {
			var h int64
			var d SchedulingDeployment
			if err := rows.Scan(&h, &d.DeploymentID, &d.AwakeSeconds, &d.PresentSeconds, &d.Yielded, &d.YieldedTo, &d.Wakes); err != nil {
				return err
			}
			getHour(h).Deployments = append(getHour(h).Deployments, d)
			return nil
		}); err != nil {
		return nil, err
	}
	hours := make([]int64, 0, len(byHour))
	for h := range byHour {
		hours = append(hours, h)
	}
	slices.Sort(hours)
	out := make([]SchedulingHour, len(hours))
	for i, h := range hours {
		out[i] = *byHour[h]
	}
	return out, nil
}

func exportSchedulingRows(ctx context.Context, db *sql.DB, query string, beforeMS int64, visit func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query, beforeMS)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
