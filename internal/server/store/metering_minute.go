package store

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// The scheduling leader's minute of metering (ADR 0103 decision 2 and its
// amendment of 2026-12-10): the card time it sampled, the sample counted on
// its hour, the hours every writer has written closed, and the writers
// silent for a day forgotten. A minute is written in transactions of at
// most cardTimeMinuteChunk card time rows, each fenced by the scheduling
// generation, so a leader that is no longer one writes nothing more, and
// each row takes a minute once (card_time_hourly.last_minute_ms), so no
// part of a minute is counted twice. Its first transaction counts it in its
// hour's partial_samples before any of its card time, and its last moves it
// to card_samples with its last rows, so no row ever holds more minutes
// than its hour's card_samples plus partial_samples, and a minute cut
// between the two stays counted as partial.

// cardTimeMinuteChunk is the most card time rows one transaction of a
// minute writes. A minute's rows are the deployments and card models that
// held cards (about 1000 at the platform's scale target); written in one
// transaction they held the writer over the 30 ms target, and a chunk keeps
// each transaction within it on a quiet host (ADR 0103, amendment of
// 2026-12-10).
const cardTimeMinuteChunk = 200

// errMeteringMinuteWithoutKey refuses a sampled minute that names no key:
// without one its rows could not tell it from a minute they took already.
var errMeteringMinuteWithoutKey = errors.New("a sampled metering minute needs its key (MeteringMinute.MinuteMS)")

// errMeteringMinuteSuperseded refuses a minute whose hour has begun a
// minute with a later key, before it writes any card time: two metering
// terms of one process can overlap (one ending after the next began), and
// the older term's minute, begun nowhere, would add to rows no sample
// count covers.
var errMeteringMinuteSuperseded = errors.New("a later metering minute has begun on this minute's hour")

// errMeteringHourClosedMidMinute stops a minute whose hour closed between
// two of its transactions. Only the scheduling leader closes hours, in the
// last transaction of a minute, and an hour closes only after every live
// writer has written past it, so this is not expected even while two
// terms of one process overlap; it is checked so that a row of a closed
// hour is never changed.
var errMeteringHourClosedMidMinute = errors.New("the metering hour closed between two transactions of its minute")

// MeteringMinute is what the scheduling leader's minute writes.
type MeteringMinute struct {
	// Writer is the leader's own metering writer: hours close only while
	// its row is alive.
	Writer string
	// NowMS is the leader's clock, which liveness and closing are judged by.
	NowMS int64
	// LiveSinceMS is when live token accumulation began (UsageRollupState):
	// the hours before it are never periods.
	LiveSinceMS int64
	// MinuteMS is the minute's key, greater than the key of every minute
	// written before it by any leader: the leader takes metering.NextStamp
	// of its clock over the newest key it knows, which it reads at the
	// start of its term (LastMeteringMinute), so keys rise whatever the
	// leaders' clocks do. It only orders minutes: the hour a minute counts
	// on is its sample's. A sampled minute needs one.
	MinuteMS int64
	// Sampled reports a sample taken: Card holds it, and its hour counts
	// one sample. A minute whose snapshot read failed has none, and its
	// hour shows the gap.
	Sampled bool
	Card    rollup.CardTimeSample
}

// MeteringCommit is what a minute did.
type MeteringCommit struct {
	// CardRows are the card time rows the sample added to; LateCardRows
	// those of them that belonged to a closed hour and went to the first
	// open one (a clock that stepped back).
	CardRows, LateCardRows int
	// Closed are the hours the minute closed, oldest first.
	Closed []int64
	// Forgotten are the writer rows it deleted.
	Forgotten int
}

// CommitMeteringMinute writes the scheduling leader's minute of metering in
// transactions of at most cardTimeMinuteChunk card time rows. A stale
// scheduling generation refuses a transaction with
// ErrStaleSchedulingGeneration. The caller drops the minute on any error
// (ADR 0103 Q4): what committed before the error stays, nothing is given
// back, and nothing is counted twice. The commit it returns with an error
// is what the committed transactions did.
func (s *Store) CommitMeteringMinute(ctx context.Context, m MeteringMinute) (MeteringCommit, error) {
	return s.commitMeteringMinuteIn(ctx, m, cardTimeMinuteChunk, nil)
}

// meteringMinutePlan is what the first transaction of a minute decides: the
// hour its sample counts on (0 when it counts none), whether that hour is a
// late one, and the card time rows, by tenant in key order.
type meteringMinutePlan struct {
	hour int64
	late bool
	rows []CardTimeHourly
}

// commitMeteringMinuteIn is CommitMeteringMinute with chunk rows a
// transaction. Between two transactions it calls between, when given, with
// how many committed: a test stops a minute part-way there.
func (s *Store) commitMeteringMinuteIn(ctx context.Context, m MeteringMinute, chunk int, between func(committed int) error) (MeteringCommit, error) {
	var out MeteringCommit
	if m.Sampled && m.MinuteMS <= 0 {
		return out, errMeteringMinuteWithoutKey
	}
	var plan meteringMinutePlan
	for i := 0; i == 0 || i*chunk < len(plan.rows); i++ {
		if i > 0 && between != nil {
			if err := between(i); err != nil {
				return out, err
			}
		}
		var step MeteringCommit
		err := s.WithSchedulingTx(ctx, func(t *SchedulingTx) error {
			tx := t.store.db
			step = MeteringCommit{}
			if i == 0 {
				p, err := planMeteringMinute(tx, m)
				if err != nil {
					return err
				}
				plan = p
				if plan.hour > 0 {
					if err := beginMeteringMinute(tx, plan.hour, m.MinuteMS); err != nil {
						return err
					}
				}
			} else {
				closed, err := closedThrough(tx)
				if err != nil {
					return err
				}
				if closed >= plan.hour {
					return errMeteringHourClosedMidMinute
				}
			}
			part := plan.rows[min(i*chunk, len(plan.rows)):min((i+1)*chunk, len(plan.rows))]
			if err := t.store.addCardTimeChunk(tx, part); err != nil {
				return err
			}
			step.CardRows = len(part)
			if plan.late {
				step.LateCardRows = len(part)
			}
			if (i+1)*chunk >= len(plan.rows) {
				if plan.hour > 0 {
					if err := finishMeteringMinute(tx, plan.hour, m.MinuteMS); err != nil {
						return err
					}
				}
				var err error
				step.Closed, step.Forgotten, err = closeWrittenHours(tx, m)
				return err
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		out.CardRows += step.CardRows
		out.LateCardRows += step.LateCardRows
		out.Closed, out.Forgotten = step.Closed, step.Forgotten
	}
	return out, nil
}

// planMeteringMinute decides where m's sample goes. Hours before the first
// period are not periods: their samples write nothing.
func planMeteringMinute(tx *gorm.DB, m MeteringMinute) (meteringMinutePlan, error) {
	var plan meteringMinutePlan
	anchor, err := meteringAnchor(tx)
	if err != nil {
		return plan, err
	}
	closed, err := closedThrough(tx)
	if err != nil {
		return plan, err
	}
	if !m.Sampled || anchor == 0 || m.Card.HourMS < metering.FirstPeriod(anchor, m.LiveSinceMS) {
		return plan, nil
	}
	plan.hour, plan.late = metering.LateHour(m.Card.HourMS, anchor, closed)
	byTenant := cardTimeRows(plan.hour, m.Card.Rows)
	for _, tenant := range slices.Sorted(maps.Keys(byTenant)) {
		for _, r := range byTenant[tenant] {
			r.LastMinuteMS = m.MinuteMS
			plan.rows = append(plan.rows, r)
		}
	}
	return plan, nil
}

// beginMeteringMinute counts the minute keyed minuteMS in hour's
// partial_samples, before any of its card time is written: the period takes
// the key only while its started_minute_ms is below it, so the first
// transaction of a minute written again counts nothing. A minute whose
// hour began a later key is refused with errMeteringMinuteSuperseded.
func beginMeteringMinute(tx *gorm.DB, hour, minuteMS int64) error {
	var started []int64
	if err := tx.Model(&MeteringPeriod{}).Where("hour_ms = ?", hour).Limit(1).Pluck("started_minute_ms", &started).Error; err != nil {
		return err
	}
	if len(started) > 0 && started[0] > minuteMS {
		return errMeteringMinuteSuperseded
	}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "hour_ms"}},
		DoUpdates: clause.Assignments(map[string]any{
			"partial_samples":   gorm.Expr("metering_periods.partial_samples + 1"),
			"started_minute_ms": gorm.Expr("excluded.started_minute_ms"),
		}),
		Where: clause.Where{Exprs: []clause.Expression{gorm.Expr("metering_periods.started_minute_ms < excluded.started_minute_ms")}},
	}).Create(&MeteringPeriod{HourMS: hour, PartialSamples: 1, StartedMinuteMS: minuteMS}).Error
}

// finishMeteringMinute moves the minute keyed minuteMS from hour's
// partial_samples to its card_samples, in the transaction of its last card
// time rows, once: only while it is the minute begun on the hour and not
// yet finished. A minute begun before a later one stays partial.
func finishMeteringMinute(tx *gorm.DB, hour, minuteMS int64) error {
	return tx.Model(&MeteringPeriod{}).
		Where("hour_ms = ? AND started_minute_ms = ? AND finished_minute_ms < ?", hour, minuteMS, minuteMS).
		Updates(map[string]any{
			"card_samples":       gorm.Expr("card_samples + 1"),
			"partial_samples":    gorm.Expr("partial_samples - 1"),
			"finished_minute_ms": minuteMS,
		}).Error
}

// addCardTimeChunk adds a chunk of a minute's rows, in tenant order, each
// tenant's run through its handle.
func (s *Store) addCardTimeChunk(tx *gorm.DB, rows []CardTimeHourly) error {
	for len(rows) > 0 {
		n := 1
		for n < len(rows) && rows[n].TenantID == rows[0].TenantID {
			n++
		}
		if err := s.InTenant(rows[0].TenantID).addCardTimeHours(tx, rows[:n]); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
}

// closeWrittenHours closes the hours every writer has written and forgets
// the writers silent for a day, judged at m.NowMS: the last transaction of
// m's minute, after all its card time.
func closeWrittenHours(tx *gorm.DB, m MeteringMinute) ([]int64, int, error) {
	anchor, err := meteringAnchor(tx)
	if err != nil {
		return nil, 0, err
	}
	closed, err := closedThrough(tx)
	if err != nil {
		return nil, 0, err
	}
	var rows []MeteringWriter
	if err := tx.Order("id").Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	writers := make([]metering.Writer, len(rows))
	for i, r := range rows {
		writers[i] = metering.Writer{ID: r.ID, FlushedThroughMS: r.FlushedThroughMS, LastFlushMS: r.LastFlushMS}
	}
	hours := metering.Closable(m.NowMS, m.Writer, writers, metering.Periods{ClosedThroughMS: closed, AnchorMS: anchor, LiveSinceMS: m.LiveSinceMS})
	if len(hours) > 0 {
		periods := make([]MeteringPeriod, len(hours))
		for i, h := range hours {
			periods[i] = MeteringPeriod{HourMS: h, ClosedAtMS: &m.NowMS}
		}
		// An hour closes once: a row closed already keeps its time.
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "hour_ms"}},
			DoUpdates: clause.Assignments(map[string]any{"closed_at_ms": gorm.Expr("coalesce(metering_periods.closed_at_ms, excluded.closed_at_ms)")}),
		}).Create(&periods).Error; err != nil {
			return nil, 0, err
		}
	}
	forgotten := 0
	if gone := metering.Forgotten(m.NowMS, m.Writer, writers); len(gone) > 0 {
		res := tx.Where("id IN ?", gone).Delete(&MeteringWriter{})
		if res.Error != nil {
			return nil, 0, res.Error
		}
		forgotten = int(res.RowsAffected)
	}
	return hours, forgotten, nil
}

// LastMeteringMinute is the newest minute key any leader began a minute
// with (metering_periods.started_minute_ms), 0 before any: a new leader's
// keys go above it. It reads the writer, which the leader's own minutes go
// through, once a term; the periods are one row an hour of the retention.
func (s *Store) LastMeteringMinute(ctx context.Context) (int64, error) {
	var last int64
	err := s.db.WithContext(ctx).Raw(`SELECT COALESCE(MAX(started_minute_ms), 0) FROM metering_periods`).Row().Scan(&last)
	return last, err
}

// cardTimeRows groups a sample's rows by tenant, at hour, in key order.
func cardTimeRows(hour int64, sample map[rollup.CardTimeKey]rollup.CardTime) map[TenantID][]CardTimeHourly {
	out := map[TenantID][]CardTimeHourly{}
	for _, k := range slices.SortedFunc(maps.Keys(sample), compareCardTimeKeys) {
		c := sample[k]
		tenant := TenantID(k.TenantID)
		out[tenant] = append(out[tenant], CardTimeHourly{HourMS: hour, TenantID: tenant, OwnerAccountID: k.OwnerAccountID,
			DeploymentID: k.DeploymentID, GPUModel: k.GPUModel,
			CardTimeCounts: CardTimeCounts{CardMS: c.CardMS, WholeCardSeconds: c.WholeCardSeconds, InstanceSeconds: c.InstanceSeconds}})
	}
	return out
}

func compareCardTimeKeys(a, b rollup.CardTimeKey) int {
	return cmp.Or(cmp.Compare(a.HourMS, b.HourMS), cmp.Compare(a.TenantID, b.TenantID), cmp.Compare(a.OwnerAccountID, b.OwnerAccountID),
		cmp.Compare(a.DeploymentID, b.DeploymentID), cmp.Compare(a.GPUModel, b.GPUModel))
}

// MeteringState is where the metering periods stand at a moment: the first
// period, the last closed hour, and the hour the moment falls in with the
// minutes of it the scheduling leader has sampled card time in so far. An
// operator reads a stalled close and a stalled sampler from it.
type MeteringState struct {
	// FirstPeriodMS is the start of the first period
	// (metering.FirstPeriod): an hour before it is neither sampled nor
	// closed, so its CardSamples stays 0.
	FirstPeriodMS int64
	// ClosedThroughMS is the start of the last closed hour, 0 before any.
	ClosedThroughMS int64
	// HourMS is the start of the hour nowMS falls in; CardSamples its
	// sampled minutes and PartialSamples its minutes begun and not
	// finished (cut part-way, or being written at that moment), 0 while the
	// hour has no period row yet.
	HourMS         int64
	CardSamples    int64
	PartialSamples int64
	// MinuteKeyLeadMS is how far the key of the hour's last minute is
	// ahead of nowMS, 0 when it is not: a leader whose clock ran ahead
	// left keys its successors go on above (ADR 0103 refinement 8.10).
	MinuteKeyLeadMS int64
	// DroppedRows are the token usage rows writers dropped, summed over the
	// periods that recorded drops (metering_periods.dropped_rows), and
	// DroppedLatestRecordedHourMS the newest period that recorded any, 0
	// when none did: the hour the drop was recorded in, not the hour the
	// dropped usage belonged to, which is that hour or an earlier one.
	DroppedRows                 int64
	DroppedLatestRecordedHourMS int64
}

// MeteringState reads where the metering periods stand at nowMS, live
// token accumulation having begun at liveSinceMS: three primary-key reads
// of metering_periods, and one of its partial index over the hours that
// counted dropped rows.
func (s *Store) MeteringState(ctx context.Context, nowMS, liveSinceMS int64) (MeteringState, error) {
	db := s.reader().WithContext(ctx)
	out := MeteringState{HourMS: metering.HourOf(nowMS)}
	anchor, err := meteringAnchor(db)
	if err != nil {
		return out, err
	}
	out.FirstPeriodMS = metering.FirstPeriod(anchor, liveSinceMS)
	closed, err := closedThrough(db)
	if err != nil {
		return out, err
	}
	out.ClosedThroughMS = closed
	var hour []MeteringPeriod
	if err := db.Select("card_samples", "partial_samples", "started_minute_ms").Where("hour_ms = ?", out.HourMS).Limit(1).Find(&hour).Error; err != nil {
		return out, err
	}
	if len(hour) > 0 {
		out.CardSamples, out.PartialSamples = hour[0].CardSamples, hour[0].PartialSamples
		out.MinuteKeyLeadMS = max(hour[0].StartedMinuteMS-nowMS, 0)
	}
	if err := db.Raw(droppedRowsQuery).Row().Scan(&out.DroppedRows, &out.DroppedLatestRecordedHourMS); err != nil {
		return out, err
	}
	return out, nil
}
