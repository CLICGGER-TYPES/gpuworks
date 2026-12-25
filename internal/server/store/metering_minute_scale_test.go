package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// TestAMeteringMinuteChunkHoldsTheWriterBriefly is the gate of
// cardTimeMinuteChunk (ADR 0103 decision 2, amendment of 2026-12-10): at
// the platform's scale, 1000 card time rows a minute (500 deployments on two
// card models, over 20 tenants) on a database file holding 31 days of hours,
// every transaction of a minute holds the writer under 30 ms, measured from
// BEGIN to COMMIT. A larger chunk that fails it is too large. It measures
// wall time on a database file, so it runs on request on an idle host
// (docs/dev/testing.md, 负载用例):
//
//	GPUWORKS_TEST_PERF=1 go test -tags tenantguard -count=1 -v -run '^TestAMeteringMinuteChunkHoldsTheWriterBriefly$' ./internal/server/store/
//
// TestAMeteringMinuteIsWrittenInChunksThatAddUpToOneMinute holds the
// chunking itself in the default suite.
func TestAMeteringMinuteChunkHoldsTheWriterBriefly(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("write-lock hold on a database file; set GPUWORKS_TEST_PERF=1 on an idle host to run (full command in the test's doc comment)")
	}
	const (
		tenants     = 20
		deployments = 500
		days        = 31
		minutes     = 90
		target      = 30 * time.Millisecond
	)
	st, err := Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for id := 2; id <= tenants; id++ {
		if err := st.DB().Create(&Tenant{ID: TenantID(id), Slug: fmt.Sprintf("t%d", id), Name: fmt.Sprintf("T%d", id)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hour := time.Hour.Milliseconds()
	// The month of hours before, each with the minute's 1000 rows.
	if err := st.DB().Exec(`WITH RECURSIVE h(x) AS (SELECT ? UNION ALL SELECT x + ? FROM h WHERE x + ? < ?),
		d(y) AS (SELECT 0 UNION ALL SELECT y + 1 FROM d WHERE y + 1 < ?)
		INSERT INTO card_time_hourly (hour_ms, tenant_id, owner_account_id, deployment_id, gpu_model, card_ms, whole_card_seconds, instance_seconds, last_minute_ms)
		SELECT x, 1 + (y / 2) % ?, (y / 2) % 37, 1 + y / 2, CASE y % 2 WHEN 0 THEN 'H20' ELSE 'A100' END, 3600000, 3600, 3600, x FROM h, d`,
		start-days*24*hour, hour, hour, start, 2*deployments, tenants).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`DELETE FROM metering_periods`).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&MeteringPeriod{HourMS: start}).Error; err != nil {
		t.Fatal(err)
	}
	holdings := make([]rollup.CardHolding, 0, 2*deployments)
	for d := 1; d <= deployments; d++ {
		for _, model := range []string{"H20", "A100"} {
			holdings = append(holdings, rollup.CardHolding{TenantID: uint(1 + (d-1)%tenants), OwnerAccountID: uint((d - 1) % 37), DeploymentID: uint(d),
				Cards: []rollup.HeldCard{{Model: model, Share: 1}}})
		}
	}
	holds := timeMeteringMinutes(st)
	var all []time.Duration
	for minute := 1; minute <= minutes; minute++ {
		at := time.UnixMilli(start + int64(minute)*minuteMS)
		now := at.UnixMilli()
		// The leader's own writer stays alive, so the hours close.
		if _, err := st.FlushTokenUsage(context.Background(), TokenFlush{Writer: "leader", AtMS: now, Stamp: now}); err != nil {
			t.Fatal(err)
		}
		holds.on.Store(true)
		out, err := st.CommitMeteringMinute(context.Background(), MeteringMinute{Writer: "leader", NowMS: now + 1, MinuteMS: now, Sampled: true,
			Card: rollup.SampleCardTime(at, time.Minute, holdings)})
		holds.on.Store(false)
		if err != nil {
			t.Fatal(err)
		}
		if out.CardRows != 2*deployments {
			t.Fatalf("minute %d wrote %d rows, want %d", minute, out.CardRows, 2*deployments)
		}
		held := holds.take()
		if want := (2*deployments + cardTimeMinuteChunk - 1) / cardTimeMinuteChunk; len(held) != want {
			t.Fatalf("minute %d took %d transactions, want %d", minute, len(held), want)
		}
		for i, d := range held {
			if d > target {
				t.Errorf("minute %d, transaction %d held the writer %v, over the %v target", minute, i+1, d, target)
			}
		}
		all = append(all, held...)
	}
	slices.Sort(all)
	t.Logf("%d minutes of %d rows in chunks of %d: %d transactions, writer held p50 %v, p99 %v, max %v (target %v); race=%v",
		minutes, 2*deployments, cardTimeMinuteChunk, len(all), all[len(all)/2], all[(len(all)-1)*99/100], all[len(all)-1], target, raceDetectorEnabled)
}

// meteringMinuteHolds times, from BEGIN to COMMIT, the transactions begun
// while on is set.
type meteringMinuteHolds struct {
	on   atomic.Bool
	mu   sync.Mutex
	held []time.Duration
}

func (h *meteringMinuteHolds) take() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.held
	h.held = nil
	return out
}

func timeMeteringMinutes(s *Store) *meteringMinuteHolds {
	h := &meteringMinuteHolds{}
	pool := &meteringMinutePool{ConnPool: s.db.ConnPool, holds: h}
	s.db.ConnPool, s.db.Statement.ConnPool = pool, pool
	return h
}

type meteringMinutePool struct {
	gorm.ConnPool
	holds *meteringMinuteHolds
}

func (p *meteringMinutePool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	beginner, ok := p.ConnPool.(gorm.ConnPoolBeginner)
	if !ok {
		return nil, gorm.ErrInvalidTransaction
	}
	tx, err := beginner.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	committer, ok := tx.(gorm.TxCommitter)
	if !ok {
		return nil, gorm.ErrInvalidTransaction
	}
	return &meteringMinuteTx{ConnPool: tx, committer: committer, holds: p.holds, timed: p.holds.on.Load(), began: time.Now()}, nil
}

type meteringMinuteTx struct {
	gorm.ConnPool
	committer gorm.TxCommitter
	holds     *meteringMinuteHolds
	timed     bool
	began     time.Time
}

func (t *meteringMinuteTx) Commit() error {
	err := t.committer.Commit()
	if t.timed {
		t.holds.mu.Lock()
		t.holds.held = append(t.holds.held, time.Since(t.began))
		t.holds.mu.Unlock()
	}
	return err
}

func (t *meteringMinuteTx) Rollback() error { return t.committer.Rollback() }
