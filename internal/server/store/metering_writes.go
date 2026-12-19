package store

import (
	"context"
	"errors"
	"fmt"
	"math"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// The token writes of the metering writers (ADR 0103 decision 2): every
// process that serves requests writes its token usage each minute, empty or
// not, with its row in metering_writers in the same transaction, so the
// scheduling leader knows when an hour has everything it will ever get. A
// process's first write, before the gateway takes requests, is what
// registers it.

// MeteringWriterDone is the watermark of a writer that stopped: it adds to
// no hour any more, so it holds none open. The row stays until it is
// forgotten, so a last write whose outcome was unknown can still be told
// committed or not; a write that is not final starts the writer again.
const MeteringWriterDone = math.MaxInt64

// ErrTokenWriteRolledBack marks a failed token write that certainly did not
// commit: it failed before its commit was asked for. Its delta can go back
// to the accumulator; any other failure leaves the outcome unknown, and the
// writer keeps the delta pending.
var ErrTokenWriteRolledBack = errors.New("token write rolled back")

// PendingUsage is a token write whose outcome was unknown when it failed:
// its stamp and the delta it carried. The writer keeps it instead of giving
// the delta back, and the next write resolves it in its own transaction
// (the ADR 0120 addendum to ADR 0103).
type PendingUsage struct {
	Stamp int64
	Delta map[rollup.UsageKey]rollup.Usage
}

// TokenFlush is one minute's write of a metering writer.
type TokenFlush struct {
	// Writer is the writer's row id and MemberID its cluster member (0 on
	// a server that is no member).
	Writer   string
	MemberID int64
	// AtMS is when the delta was taken; the watermark follows from it.
	AtMS int64
	// Stamp is the row's new last_flush_ms, greater than every stamp the
	// writer tried before (metering.NextStamp over the last one tried).
	Stamp int64
	// Delta is the usage taken from the accumulator since the last write.
	Delta map[rollup.UsageKey]rollup.Usage
	// Pending are the writer's earlier writes whose outcome is unknown,
	// oldest first.
	Pending []PendingUsage
	// PendingStats are the writer's earlier service-quality and GPU writes
	// whose outcome is unknown, resolved in the same transaction before
	// LastFlushMS advances (ADR 0120 decision 4.4).
	PendingStats []PendingStats
	// Final is the writer's last write: its row is marked done.
	Final bool
	// RowSeen reports that a write of this writer succeeded before, so its
	// row existed: a row missing now was forgotten (a member cut off for a
	// day, or the closer's clock far ahead of the writer's), and any
	// pending write may have committed before that.
	RowSeen bool
}

// TokenFlushResult is what a write did.
type TokenFlushResult struct {
	// Rows are the usage rows the write added to; LateRows those of them
	// that belonged to a closed hour and went to the first open one.
	Rows, LateRows int
	// Resolved are the pending writes found committed already, whose
	// deltas this write left out.
	Resolved int
	// Dropped are the pending writes that could not be told committed or
	// not, because the writer's row was gone and it may have been
	// forgotten since they were made (TokenFlush.RowSeen, or
	// metering.MayBeForgotten): their deltas are left out rather than risk
	// counting them twice.
	Dropped int
	// DroppedRows are the distinct usage rows (keys) of those writes, a key
	// two of them dropped counted once, and DroppedRequests
	// their requests; DroppedRecordedHourMS is the open hour whose period row
	// records the rows (metering_periods.dropped_rows), 0 when none dropped:
	// where the drop was recorded, not the hours the usage belonged to.
	DroppedRows           int
	DroppedRequests       int64
	DroppedRecordedHourMS int64
	// DroppedStats and DroppedStatsRows count pending service-quality/GPU
	// writes and distinct rows dropped alongside this write because the
	// writer's row was forgotten.
	DroppedStats     int
	DroppedStatsRows int
}

// FlushTokenUsage writes one minute of a writer's token usage in one
// transaction:
//
//  1. it reads the writer's row: a pending write whose stamp is at or
//     below the row's committed, and is left out (every write carries the
//     pending ones before it, so the row's stamp says how far they got);
//     the others are added with this one. Without a row, a pending write
//     did not commit, unless the row may have been forgotten since it was
//     made (the writer saw its row before, or the write is nearly a day
//     old): that one is dropped (Dropped);
//  2. a delta of a closed hour, or of one before it, goes to the first open
//     hour (closed hours never change) and is counted late;
//  3. each tenant's rows are added through its handle;
//  4. the row's watermark advances and its stamp becomes f.Stamp; a final
//     write marks the row done. A writer without a row, or whose row is
//     done, starts at the watermark of f.AtMS.
//
// An empty delta writes the row all the same: an hour no process served is
// closed only because every writer says it is done with it. A failure before
// the commit is wrapped in ErrTokenWriteRolledBack. A final write is classed
// as such for a stop that gives it up (stopCallFinalUsage).
func (s *Store) FlushTokenUsage(ctx context.Context, f TokenFlush) (TokenFlushResult, error) {
	var out TokenFlushResult
	if f.Writer == "" {
		return out, fmt.Errorf("%w: a token write names its writer", ErrTokenWriteRolledBack)
	}
	if f.Final {
		ctx = withStopCallClass(ctx, stopCallFinalUsage)
	}
	committing := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		out = TokenFlushResult{}
		var row MeteringWriter
		found := true
		if err := tx.Where("id = ?", f.Writer).Take(&row).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			found = false
		} else if err != nil {
			return err
		}
		delta := make(map[rollup.UsageKey]rollup.Usage, len(f.Delta))
		add := func(from map[rollup.UsageKey]rollup.Usage) {
			for k, u := range from {
				sum := delta[k]
				sum.Add(u)
				delta[k] = sum
			}
		}
		droppedKeys := map[rollup.UsageKey]bool{}
		for _, p := range f.Pending {
			switch {
			case found && p.Stamp <= row.LastFlushMS:
				out.Resolved++
				continue
			case !found && (f.RowSeen || metering.MayBeForgotten(p.Stamp, f.AtMS)):
				out.Dropped++
				for k, u := range p.Delta {
					droppedKeys[k] = true
					out.DroppedRequests += u.Requests
				}
				continue
			}
			add(p.Delta)
		}
		add(f.Delta)
		out.DroppedRows = len(droppedKeys)
		moved, late, err := moveFromClosedHours(tx, delta)
		if err != nil {
			return err
		}
		out.Rows, out.LateRows = len(moved), late
		if len(moved) > 0 {
			if err := s.addUsageTx(tx, moved, keylessRequestTenant); err != nil {
				return err
			}
		}
		if out.DroppedRows > 0 {
			if out.DroppedRecordedHourMS, err = countDroppedRows(tx, f.AtMS, out.DroppedRows); err != nil {
				return err
			}
		}
		if len(f.PendingStats) > 0 {
			var err error
			out.DroppedStats, out.DroppedStatsRows, err = s.applyPendingStatsTx(tx, found, row.LastFlushMS, f.RowSeen, f.AtMS, f.PendingStats)
			if err != nil {
				return err
			}
		}
		watermark := metering.Watermark(f.AtMS)
		if found && row.FlushedThroughMS != MeteringWriterDone {
			watermark = metering.Advance(row.FlushedThroughMS, f.AtMS)
		}
		if f.Final {
			watermark = MeteringWriterDone
		}
		next := MeteringWriter{ID: f.Writer, MemberID: f.MemberID, FlushedThroughMS: watermark, LastFlushMS: f.Stamp}
		if err := tx.Save(&next).Error; err != nil {
			return err
		}
		committing = true
		return nil
	})
	if err != nil && !committing {
		err = fmt.Errorf("%w: %w", ErrTokenWriteRolledBack, err)
	}
	return out, err
}

// countDroppedRows adds rows dropped pending rows to the period row of the
// open hour a write at atMS adds to (metering.OpenHour; closed hours never
// change), so an undercount stays readable after the process that dropped
// them is gone (ADR 0103 refinement 8.8). It returns that hour.
func countDroppedRows(tx *gorm.DB, atMS int64, rows int) (int64, error) {
	closed, err := closedThrough(tx)
	if err != nil {
		return 0, err
	}
	anchor, err := meteringAnchor(tx)
	if err != nil {
		return 0, err
	}
	hour := metering.OpenHour(atMS, anchor, closed)
	err = tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "hour_ms"}},
		DoUpdates: clause.Assignments(map[string]any{"dropped_rows": gorm.Expr("metering_periods.dropped_rows + excluded.dropped_rows")}),
	}).Create(&MeteringPeriod{HourMS: hour, DroppedRows: int64(rows)}).Error
	return hour, err
}

// droppedRowsQuery sums the dropped rows over the periods that count any,
// read from idx_metering_periods_dropped alone.
const droppedRowsQuery = `SELECT COALESCE(SUM(dropped_rows), 0), COALESCE(MAX(hour_ms), 0) FROM metering_periods WHERE dropped_rows > 0`

// moveFromClosedHours is delta with every key of a closed hour, or of a
// period before it, moved to the first open hour (closed hours never
// change, ADR 0103 decision 2); an hour before the anchor is no period and
// stays. It also returns how many of delta's keys moved: two that meet in
// the open hour count two.
func moveFromClosedHours(tx *gorm.DB, delta map[rollup.UsageKey]rollup.Usage) (map[rollup.UsageKey]rollup.Usage, int, error) {
	closed, err := closedThrough(tx)
	if err != nil {
		return nil, 0, err
	}
	anchor, err := meteringAnchor(tx)
	if err != nil {
		return nil, 0, err
	}
	moved := make(map[rollup.UsageKey]rollup.Usage, len(delta))
	late := 0
	for k, u := range delta {
		if to, isLate := metering.LateHour(k.HourMS, anchor, closed); isLate {
			k.HourMS = to
			late++
		}
		sum := moved[k]
		sum.Add(u)
		moved[k] = sum
	}
	return moved, late, nil
}

// closedThrough is the start of the last closed hour, 0 before any closed:
// the newest closed row, read from the end of the primary key (closed rows
// come before the open ones).
func closedThrough(db *gorm.DB) (int64, error) {
	var hours []int64
	if err := db.Model(&MeteringPeriod{}).Where("closed_at_ms IS NOT NULL").Order("hour_ms DESC").Limit(1).Pluck("hour_ms", &hours).Error; err != nil {
		return 0, err
	}
	if len(hours) == 0 {
		return 0, nil
	}
	return hours[0], nil
}

// meteringAnchor is the first metering period: the earliest period row,
// which before any hour closed is the anchor the migration wrote. 0 when
// there is none.
func meteringAnchor(db *gorm.DB) (int64, error) {
	var hours []int64
	if err := db.Model(&MeteringPeriod{}).Order("hour_ms").Limit(1).Pluck("hour_ms", &hours).Error; err != nil {
		return 0, err
	}
	if len(hours) == 0 {
		return 0, nil
	}
	return hours[0], nil
}

// MeteringClosedThrough is the start of the last closed metering hour, 0
// before any closed.
func (s *Store) MeteringClosedThrough(ctx context.Context) (int64, error) {
	return closedThrough(s.reader().WithContext(ctx))
}

// MeteringWriters reads every writer's row, by id.
func (s *Store) MeteringWriters(ctx context.Context) ([]MeteringWriter, error) {
	var out []MeteringWriter
	err := s.reader().WithContext(ctx).Order("id").Find(&out).Error
	return out, err
}
