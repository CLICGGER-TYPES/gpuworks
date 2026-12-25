package statsdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

func TestMergeIntoDeterministicMaxAndMetadata(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	h1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()
	h2 := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC).UnixMilli()
	day := rollup.DayOf(time.UnixMilli(h1), time.UTC)

	pA := filepath.Join(dir, "memberA-stats.db")
	pB := filepath.Join(dir, "memberB-stats.db")
	pC := filepath.Join(dir, "memberC-stats.db")

	// Member A: has full hour h1, partial hour h2, tenancy=1, dep 10.
	sA, err := Open(pA)
	if err != nil {
		t.Fatal(err)
	}
	if err := sA.AddGPUTime(ctx,
		map[rollup.GPUTimeKey]rollup.GPUTime{
			{HourMS: h1, DeploymentID: 10, GPUModel: "H100"}: {GPUSeconds: 3600, WholeGPUSeconds: 3600, InstanceSeconds: 3600, MaxInstances: 2},
			{HourMS: h2, DeploymentID: 10, GPUModel: "H100"}: {GPUSeconds: 1200, WholeGPUSeconds: 1200, InstanceSeconds: 1200, MaxInstances: 1},
		},
		map[rollup.CapacityKey]rollup.Capacity{
			{HourMS: h1, GPUModel: "H100"}: {TotalGPUSeconds: 7200, SchedulableGPUSeconds: 7200},
			{HourMS: h2, GPUModel: "H100"}: {TotalGPUSeconds: 2400, SchedulableGPUSeconds: 2400},
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := sA.RollupDay(ctx, day, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := sA.RaiseTenancy(1); err != nil {
		t.Fatal(err)
	}
	if err := sA.Close(); err != nil {
		t.Fatal(err)
	}

	// Member B: was down for h1 (smaller), full for h2, tenancy=2, dep 42.
	sB, err := Open(pB)
	if err != nil {
		t.Fatal(err)
	}
	if err := sB.AddGPUTime(ctx,
		map[rollup.GPUTimeKey]rollup.GPUTime{
			{HourMS: h1, DeploymentID: 10, GPUModel: "H100"}: {GPUSeconds: 600, WholeGPUSeconds: 600, InstanceSeconds: 600, MaxInstances: 1},
			{HourMS: h2, DeploymentID: 10, GPUModel: "H100"}: {GPUSeconds: 3600, WholeGPUSeconds: 3600, InstanceSeconds: 3600, MaxInstances: 3},
			{HourMS: h2, DeploymentID: 42, GPUModel: "A100"}: {GPUSeconds: 1800, WholeGPUSeconds: 1800, InstanceSeconds: 1800, MaxInstances: 1},
		},
		map[rollup.CapacityKey]rollup.Capacity{
			{HourMS: h1, GPUModel: "H100"}: {TotalGPUSeconds: 1200, SchedulableGPUSeconds: 1200},
			{HourMS: h2, GPUModel: "H100"}: {TotalGPUSeconds: 7200, SchedulableGPUSeconds: 7200},
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := sB.RollupDay(ctx, day, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := sB.RaiseTenancy(sqliteutil.SecondTenantTenancy); err != nil {
		t.Fatal(err)
	}
	if err := sB.Close(); err != nil {
		t.Fatal(err)
	}

	// Member C: has scheduling + quality rows for dep 77.
	sC, err := Open(pC)
	if err != nil {
		t.Fatal(err)
	}
	if err := sC.AddQuality(ctx, map[rollup.QualityKey]rollup.Quality{
		{HourMS: h1, DeploymentID: 77, PriorityClass: "high"}: {Requests: 15, Completed: 14, OutputTokens: 2048, DecodeMS: 500},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sC.ReplaceSchedulingHours(ctx, []SchedulingHour{{
		HourMS:      h1,
		Reasons:     map[string]int64{"wake": 5},
		Cards:       []SchedulingCard{{NodeUUID: "n1", GPU: 0, Switches: 3}},
		Deployments: []SchedulingDeployment{{DeploymentID: 77, AwakeSeconds: 300, PresentSeconds: 600, Wakes: 2}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := sC.Close(); err != nil {
		t.Fatal(err)
	}

	// Merge in two different source orders to prove determinism/commutativity.
	dst1 := filepath.Join(dir, "merged1.db")
	dst2 := filepath.Join(dir, "merged2.db")
	if err := MergeInto(ctx, dst1, []string{pA, pB, pC}); err != nil {
		t.Fatal(err)
	}
	if err := MergeInto(ctx, dst2, []string{pC, pB, pA}); err != nil {
		t.Fatal(err)
	}

	check := func(path string) {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()

		tenancy, err := s.Tenancy()
		if err != nil || tenancy != sqliteutil.SecondTenantTenancy {
			t.Fatalf("%s: tenancy = %d, %v; want %d", path, tenancy, err, sqliteutil.SecondTenantTenancy)
		}
		ids, err := s.NamedIDs(ctx)
		if err != nil || ids.Deployment != 77 {
			t.Fatalf("%s: NamedIDs = %+v, %v; want Deployment=77", path, ids, err)
		}
		rolled, err := s.RolledDay(ctx, day)
		if err != nil || !rolled {
			t.Fatalf("%s: RolledDay = %v, %v; want true", path, rolled, err)
		}
		rows, err := s.GPUTimeAcrossTenants(ctx, Range{From: h1, To: h2 + 1}, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Expect dep 10 H100 at h1 (3600) and h2 (3600), and dep 42 A100 at h2 (1800).
		byKey := map[[2]int64]GPUTimeRow{}
		for _, r := range rows {
			byKey[[2]int64{r.Bucket, int64(r.DeploymentID)}] = r
		}
		if r := byKey[[2]int64{h1, 10}]; r.GPUSeconds != 3600 || r.MaxInstances != 2 {
			t.Fatalf("%s: h1 dep 10 = %+v, want 3600 / max 2", path, r)
		}
		if r := byKey[[2]int64{h2, 10}]; r.GPUSeconds != 3600 || r.MaxInstances != 3 {
			t.Fatalf("%s: h2 dep 10 = %+v, want 3600 / max 3", path, r)
		}
		if r := byKey[[2]int64{h2, 42}]; r.GPUSeconds != 1800 || r.MaxInstances != 1 {
			t.Fatalf("%s: h2 dep 42 = %+v, want 1800 / max 1", path, r)
		}
		caps, err := s.Capacity(ctx, Range{From: h1, To: h2 + 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(caps) != 2 || caps[0].TotalGPUSeconds != 7200 || caps[1].TotalGPUSeconds != 7200 {
			t.Fatalf("%s: capacity = %+v, want two hours of 7200", path, caps)
		}
		qRows, err := s.QualityAcrossTenants(ctx, Range{From: h1, To: h2 + 1}, 77)
		if err != nil || len(qRows) != 1 || qRows[0].Quality.Requests != 15 {
			t.Fatalf("%s: quality dep 77 = %+v, %v", path, qRows, err)
		}
	}
	check(dst1)
	check(dst2)
}

func TestMergeIntoRefusesMissingSourceWithoutCreatingFile(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent-stats.db")
	dst := filepath.Join(dir, "merged.db")
	err := MergeInto(context.Background(), dst, []string{missing})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MergeInto(missing) err = %v, want os.ErrNotExist", err)
	}
	if _, statErr := os.Stat(missing); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("MergeInto created missing source file %s: %v", missing, statErr)
	}
}
