package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/opsstats/opsmodel"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

func TestOpsStatsRepoNilSafety(t *testing.T) {
	var nilStore *Store
	if got := nilStore.OpsStatsRepo(); got != nil {
		t.Fatalf("nil Store.OpsStatsRepo() = %v, want nil", got)
	}
	var nilRepo *OpsStatsRepo
	ctx := context.Background()
	if _, _, err := nilRepo.LookupSettingRow("k"); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("LookupSettingRow on nil repo = %v", err)
	}
	if err := nilRepo.SaveSettingRow(ctx, "k", "v"); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("SaveSettingRow on nil repo = %v", err)
	}
	if _, err := nilRepo.SeedSettingRow(ctx, "k", "v"); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("SeedSettingRow on nil repo = %v", err)
	}
	if err := nilRepo.ReplaceSettingRow(ctx, "k", "v", func(string, bool) bool { return true }); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("ReplaceSettingRow on nil repo = %v", err)
	}
	if _, _, err := nilRepo.EnsureDataRetention(opsmodel.Retention{}); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("EnsureDataRetention on nil repo = %v", err)
	}
	if _, err := nilRepo.UsageRollupState(time.Now()); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("UsageRollupState on nil repo = %v", err)
	}
	if _, err := nilRepo.StatsRollupState(ctx); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("StatsRollupState on nil repo = %v", err)
	}
	if _, err := nilRepo.GPUTimeSnapshot(ctx); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("GPUTimeSnapshot on nil repo = %v", err)
	}
	if _, err := nilRepo.FlushTokenUsage(ctx, opsmodel.TokenFlush{}); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("FlushTokenUsage on nil repo = %v", err)
	}
	if _, err := nilRepo.FlushStats(ctx, opsmodel.StatsFlush{}); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("FlushStats on nil repo = %v", err)
	}
	if _, err := nilRepo.CommitMeteringMinute(ctx, opsmodel.MeteringMinute{}); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("CommitMeteringMinute on nil repo = %v", err)
	}
	if _, err := nilRepo.RetainUsage(ctx, 0, rollup.Day(0)); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("RetainUsage on nil repo = %v", err)
	}
	if _, err := nilRepo.RetainStats(ctx, 0, rollup.Day(0)); !errors.Is(err, errNilOpsStatsStore) {
		t.Fatalf("RetainStats on nil repo = %v", err)
	}
}

func TestMapOpsStatsErrPreservesCombinedSentinels(t *testing.T) {
	combined := fmt.Errorf("%w: %w", ErrTokenWriteRolledBack, ErrStopWriteNotSent)
	mapped := mapOpsStatsErr(combined)
	if !errors.Is(mapped, opsmodel.ErrTokenWriteRolledBack) {
		t.Fatalf("mapped error %v lost ErrTokenWriteRolledBack", mapped)
	}
	if !errors.Is(mapped, opsmodel.ErrStopWriteNotSent) {
		t.Fatalf("mapped error %v lost ErrStopWriteNotSent", mapped)
	}
	if !errors.Is(mapped, ErrStopWriteNotSent) {
		t.Fatalf("mapped error %v lost underlying store sentinel", mapped)
	}
	stale := mapOpsStatsErr(fmt.Errorf("wrap: %w", ErrStaleSchedulingGeneration))
	if !errors.Is(stale, opsmodel.ErrStaleSchedulingGeneration) {
		t.Fatalf("mapped stale error %v lost ErrStaleSchedulingGeneration", stale)
	}
}
